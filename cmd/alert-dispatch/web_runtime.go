package main

// web_runtime.go is the runtime half of the unified entry's web: everything
// NewConfigHandler serves, plus the endpoints that talk to the resident
// sender when one runs in this process.
//
//	NewRuntimeHandler(store, res) // res nil is the standalone web
//
// The standalone web (alert web without a sender) serves the same
// configuration API; the runtime endpoints answer a JSON 409 there — the
// standalone mode edits configuration only, and nothing may write an alerts
// file through it (独立模式禁止写). Where a sender runs, the page gets:
//
//	GET /api/runtime/status        — the sender's health (resident_status.go):
//	                                 运行时间、最近检查、待处理与重试数量、配置
//	                                 加载结果和各渠道实际投递状态
//	POST /api/runtime/test         — 发送测试告警: append one test alert to the
//	                                 real alerts file and follow it
//	GET /api/runtime/test/{id}     — the trace so far, optionally long-polling
//	                                 until the alert has an outcome
//	DELETE /api/runtime/test/{id}  — stop following
//
// The test alert carries a unique marker (webtest-<hex>). Track registers it
// before the line is appended, so the very round that reads the line already
// follows it, and the trace reports exactly what the real path did: read,
// aggregation (kept, absorbed, derived), the deciding rule, and each
// channel's delivery or retry (spec: 写入带唯一标识的测试告警，跟踪读取、聚合、
// 规则、各渠道投递或重试结果；被拦截、过滤或等待聚合时给出原因).
//
// The same handler wires the queue seam the import/restore confirm flow
// needs (docs/WEB-API.md 队列确认回调接缝): Count reports the affected
// instances' backlog by numeric id; Clear drops only the queues whose
// fingerprint no longer matches the confirmed configuration — the old
// targets the preview counted, never the queue the same numeric id now
// delivers through (防同号误投), never another channel's queue (误清其他队列).
// Whatever the reload timing — the sender has not run its round since the
// apply, or it has and the old queues are orphans already — the old
// fingerprint differs from the current set's, so the clear is the same
// either way, and it persists before the reply goes out.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	conf "standeside-alert/internal/config"
)

// NewRuntimeHandler is the configuration page and API plus the runtime API
// of a resident sender. r nil — the standalone alert web — keeps every
// configuration route and refuses the runtime ones. The access rules are the
// config handler's own, reused through gateRequest.
func NewRuntimeHandler(store *conf.Store, r *Resident) http.Handler {
	rt := &runtimeAPI{store: store, res: r}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/runtime/status", rt.status)
	mux.HandleFunc("POST /api/runtime/test", rt.testSend)
	mux.HandleFunc("GET /api/runtime/test/{id}", rt.testGet)
	mux.HandleFunc("DELETE /api/runtime/test/{id}", rt.testCancel)
	cfg := NewConfigHandler(store, WithQueueHooks(rt.queueHooks()))
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/api/runtime/") {
			if !gateRequest(w, req) {
				return
			}
			mux.ServeHTTP(w, req)
			return
		}
		cfg.ServeHTTP(w, req)
	})
}

// runtimeAPI is the handler NewRuntimeHandler builds for /api/runtime/*.
type runtimeAPI struct {
	store *conf.Store
	res   *Resident // nil in the standalone web: no sender runs here
}

// queueHooks is the seam NewConfigHandler's import/restore confirm flow
// fills from the sender. Without a sender there is no seam: the previews
// still name the affected instances, queue_count stays null, and the apply
// proceeds for the sender's own next round to reconcile.
func (rt *runtimeAPI) queueHooks() QueueHooks {
	if rt.res == nil {
		return QueueHooks{}
	}
	return QueueHooks{Count: rt.res.CountBacklog, Clear: rt.res.ClearChangedBacklog}
}

// unavailable is every runtime endpoint's answer in the standalone web: the
// request is well formed but no sender runs in this process to serve it.
func unavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(errorBody{Error: "no sender runs in this web (standalone configuration mode)"})
}

// ---------------------------------------------------------------- status

func (rt *runtimeAPI) status(w http.ResponseWriter, r *http.Request) {
	if rt.res == nil {
		unavailable(w)
		return
	}
	writeJSON(w, rt.res.Status())
}

// ---------------------------------------------------------------- test alert

// maxTraceWaitSeconds bounds the ?wait= long poll: one request holds a
// connection this long at most, and a page that wants to keep watching
// re-polls.
const maxTraceWaitSeconds = 30

// traceReply is GET /api/runtime/test/{id}'s answer: the marker, whether the
// alert has an outcome on every receiver yet, and the events so far.
type traceReply struct {
	ID     string       `json:"id"`
	Done   bool         `json:"done"`
	Events []TraceEvent `json:"events"`
}

// testSendBody is POST /api/runtime/test's optional body.
type testSendBody struct {
	Message string `json:"message"`
}

// testSend writes one test alert into the real alerts file and starts
// following it. The write is the real path — the same file the writers
// append to, the same read the sender's next round makes — so the trace
// shows what any alert of this deployment would do. The page must say
// before calling this that the test may produce real notifications.
func (rt *runtimeAPI) testSend(w http.ResponseWriter, r *http.Request) {
	if rt.res == nil {
		unavailable(w)
		return
	}
	var body testSendBody
	if data, ok := readOptionalBody(w, r, maxDocBytes); ok {
		if len(data) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(data)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil {
				failJSON(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	} else {
		return // readOptionalBody answered already
	}
	msg := body.Message
	if msg == "" {
		msg = "web test alert"
	}

	// Track first, append second: the round that reads the line must already
	// follow it, or the test's read event is lost. Markers are random, so the
	// duplicate-marker nil Track never happens in practice; the loop is for
	// the astronomically unlikely.
	var t *Trace
	for i := 0; i < 3 && t == nil; i++ {
		t = rt.res.Track(newTestMarker())
	}
	if t == nil {
		failJSON(w, http.StatusInternalServerError, "could not register a unique tracking id")
		return
	}
	line := runtimeTestLine(t.Marker(), msg)
	ensureAlertsFile(rt.res.alertsFile)
	if err := appendAlertLine(rt.res.alertsFile, line); err != nil {
		t.Close() // nothing was written; do not leave a trace for a line that never lands
		failJSON(w, http.StatusInternalServerError, fmt.Sprintf("cannot append to %s: %v", rt.res.alertsFile, err))
		return
	}
	writeJSON(w, struct {
		ID         string `json:"id"`
		AlertsFile string `json:"alerts_file"`
	}{ID: t.Marker(), AlertsFile: rt.res.alertsFile})
}

// readOptionalBody reads and size-caps a request body that may be empty. An
// oversized body is answered 413, anything else that fails to read 400, and
// ok is false when the caller is to stop.
func readOptionalBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		return data, true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		failJSON(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body is larger than %d bytes", tooLarge.Limit))
	} else {
		failJSON(w, http.StatusBadRequest, err.Error())
	}
	return nil, false
}

// runtimeTestLine is the alert line the web test appends: a JSON object, so
// mark passes it through and the aggregate rules see it like any alert, with
// a test_id only this test carries.
func runtimeTestLine(marker, msg string) string {
	host, _ := os.Hostname()
	return fmt.Sprintf(`{"ts": %s, "src": "alert-web", "kind": "test", "test_id": %s, "host": %s, "msg": %s}`,
		jsonString(time.Now().UTC().Format(time.RFC3339Nano)),
		jsonString(marker), jsonString(host), jsonString(msg))
}

// newTestMarker is the unique id a test alert carries and its trace follows.
func newTestMarker() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing is not a state the retry loop fixes; a marker
		// from the clock keeps the endpoint working all the same.
		return fmt.Sprintf("webtest-%016x", time.Now().UnixNano())
	}
	return "webtest-" + hex.EncodeToString(b)
}

// appendAlertLine appends one complete line to the alerts file, the way
// selfAlert and the writers do.
func appendAlertLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(line + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return errors.Join(err, werr)
}

// testGet answers with a test alert's trace so far. With ?wait=<seconds> it
// long-polls until the alert has an outcome on every receiver, the wait is
// over, or the request goes away; a page that wants to keep watching
// re-polls, because a test that sits inside an aggregation window can stay
// open past any single deadline.
func (rt *runtimeAPI) testGet(w http.ResponseWriter, r *http.Request) {
	t, ok := rt.traceOf(w, r)
	if !ok {
		return
	}
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > maxTraceWaitSeconds {
			failJSON(w, http.StatusBadRequest, fmt.Sprintf("wait must be an integer between 0 and %d seconds", maxTraceWaitSeconds))
			return
		}
		wait = time.Duration(n) * time.Second
	}
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-t.Done():
		case <-timer.C:
		case <-r.Context().Done():
			return // the client is gone; the answer has no reader
		}
	}
	done := false
	select {
	case <-t.Done():
		done = true
	default:
	}
	writeJSON(w, traceReply{ID: t.Marker(), Done: done, Events: t.Events()})
}

// testCancel stops following a test alert. The events stay readable until
// the trace is swept; the id answers 404 afterwards.
func (rt *runtimeAPI) testCancel(w http.ResponseWriter, r *http.Request) {
	t, ok := rt.traceOf(w, r)
	if !ok {
		return
	}
	t.Close()
	w.WriteHeader(http.StatusNoContent)
}

// traceOf resolves the {id} path value to a live trace, answering the JSON
// errors the endpoints share: no sender here, or no such trace.
func (rt *runtimeAPI) traceOf(w http.ResponseWriter, r *http.Request) (*Trace, bool) {
	if rt.res == nil {
		unavailable(w)
		return nil, false
	}
	t := rt.res.Lookup(r.PathValue("id"))
	if t == nil {
		failJSON(w, http.StatusNotFound, "no such test id: unknown, expired, or the sender restarted since it was issued")
		return nil, false
	}
	return t, true
}
