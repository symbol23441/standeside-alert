package main

// web_runtime_test.go exercises the runtime API NewRuntimeHandler builds:
// the access gate it shares with the configuration API, the status endpoint,
// the test alert's real path (write → read → aggregation → rules → delivery,
// with the reasons when a step stops it), the trace query with its wait and
// cancel, the standalone refusals, and the queue seam the import/restore
// confirm flow drives — counted before, cleared after, fingerprint-scoped to
// the confirmed old targets, and durable before the reply goes out.
//
// Nothing here reaches a real server or places a call: the channels a test
// sends through are file channels and webhooks against httptest servers on
// the loopback interface, and fingerprints for queues nothing may deliver
// are built from example.invalid addresses.

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	conf "standeside-alert/internal/config"
)

// rtOpts is what a runtime test env is built from; empty fields take the
// defaults (empty settings, one file channel, no rules, no aggregates).
type rtOpts struct {
	settings string
	channels string
	rules    string
	aggs     string
	running  bool
	// seed runs with the config directory before the resident loads its
	// state, so a test can start the sender with a persisted backlog.
	seed func(dir string)
}

// rtEnv is the runtime handler over a configuration directory and a resident.
type rtEnv struct {
	apiEnv
	res    *Resident
	alerts string
}

// newRuntimeAPI builds the env. running starts the sender's rounds; without
// it the test calls res.round when it wants one, so every timing the queue
// seam depends on is explicit.
func newRuntimeAPI(t *testing.T, o rtOpts) rtEnv {
	t.Helper()
	cleanResidentEnv(t)
	resetWeb(t)
	dir := t.TempDir()
	if o.settings == "" {
		o.settings = "{}\n"
	}
	if o.channels == "" {
		o.channels = fileChannelConf(filepath.Join(dir, "one.log"))
	}
	if o.rules == "" {
		o.rules = "[]"
	}
	if o.aggs == "" {
		o.aggs = "[]"
	}
	if o.seed != nil {
		o.seed(dir)
	}
	store := writeConf(t, dir, o.settings, o.channels, o.rules, o.aggs)
	alerts := filepath.Join(dir, "alerts.ndjson")
	r := newResident(t, store, alerts)
	if o.running {
		runResident(t, r)
	} else {
		r.scanEvery = time.Hour // the test drives the rounds
	}
	h := NewRuntimeHandler(store, r)
	return rtEnv{apiEnv: apiEnv{t: t, dir: dir, store: store, h: h}, res: r, alerts: alerts}
}

// newRuntimeStandalone is the handler with no resident: the standalone web.
func newRuntimeStandalone(t *testing.T) rtEnv {
	t.Helper()
	resetWeb(t)
	store, err := conf.Open(conf.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open config: %v", err)
	}
	h := NewRuntimeHandler(store, nil)
	return rtEnv{apiEnv: apiEnv{t: t, dir: store.Dir(), store: store, h: h}}
}

// seededQueue is one fingerprint's backlog the test plants in the state file.
type seededQueue struct {
	fp    string
	id    int
	texts []string
}

// seedBacklog writes the resident's state file as a version-1 document
// holding the given queues, every item due an hour out so nothing delivers
// until the test makes it due or clears it.
func seedBacklog(t *testing.T, path string, queues []seededQueue) {
	t.Helper()
	future := time.Now().Add(time.Hour).Unix()
	var qs []string
	for _, q := range queues {
		var items []string
		for _, text := range q.texts {
			items = append(items, fmt.Sprintf(`{"text":%s,"attempts":0,"next":%d}`, jsonString(text), future))
		}
		qs = append(qs, fmt.Sprintf(`%q:{"id":%d,"queue":[%s]}`, q.fp, q.id, strings.Join(items, ",")))
	}
	writeStateFile(t, path, fmt.Sprintf(`{"version":1,"inode":0,"offset":0,"retry":{%s}}`, strings.Join(qs, ",")))
}

// runtimeArchive builds a transfer ZIP carrying the given channels.json, the
// shape the import endpoints accept.
func runtimeArchive(t *testing.T, channels string) []byte {
	return transferFixture(t, channels, false)
}
func transferFixture(t *testing.T, channels string, legacy bool) []byte {
	t.Helper()
	files := []struct{ name, body string }{
		{"transfer.json", fmt.Sprintf(`{"format":1,"app":"alert","exported_at":"2026-12-20T10:00:00Z","redacted":%t}`, legacy)},
		{"settings.json", "{}\n"},
		{"channels.json", channels},
		{"rules.json", "[]\n"},
		{"aggregates.json", "[]\n"},
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// postTest sends one web test alert and returns its id.
func (e rtEnv) postTest(msg string) string {
	e.t.Helper()
	body := ""
	if msg != "" {
		b, err := json.Marshal(testSendBody{Message: msg})
		if err != nil {
			e.t.Fatal(err)
		}
		body = string(b)
	}
	rec := e.do(http.MethodPost, "/api/runtime/test", body)
	if rec.Code != 200 {
		e.t.Fatalf("test send: %d %s", rec.Code, rec.Body)
	}
	var reply struct {
		ID         string `json:"id"`
		AlertsFile string `json:"alerts_file"`
	}
	e.decode(rec, &reply)
	if reply.ID == "" || reply.AlertsFile != e.alerts {
		e.t.Fatalf("test send reply = %s", rec.Body)
	}
	return reply.ID
}

// trace queries a test alert's trace, with an optional ?wait= value.
func (e rtEnv) trace(id, wait string) (bool, []TraceEvent) {
	e.t.Helper()
	path := "/api/runtime/test/" + id
	if wait != "" {
		path += "?wait=" + wait
	}
	rec := e.do(http.MethodGet, path, "")
	if rec.Code != 200 {
		e.t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	var tr struct {
		ID     string       `json:"id"`
		Done   bool         `json:"done"`
		Events []TraceEvent `json:"events"`
	}
	e.decode(rec, &tr)
	if tr.ID != id {
		e.t.Fatalf("trace id %q, want %q", tr.ID, id)
	}
	return tr.Done, tr.Events
}

// hasEvent reports whether a stage carried a detail containing substr.
func hasEvent(events []TraceEvent, stage, substr string) bool {
	for _, ev := range events {
		if ev.Stage == stage && strings.Contains(ev.Detail, substr) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- access

// The runtime endpoints sit behind the same gate as the configuration ones:
// loopback Host, Origin on mutating requests.
func TestRuntimeAPIGuards(t *testing.T) {
	e := newRuntimeAPI(t, rtOpts{})

	if rec := e.doHost(http.MethodGet, "/api/runtime/status", "", "evil.example", nil); rec.Code != http.StatusForbidden {
		t.Errorf("foreign host on runtime: %d", rec.Code)
	}
	if rec := e.doHost(http.MethodGet, "/api/info", "", "evil.example", nil); rec.Code != http.StatusForbidden {
		t.Errorf("foreign host on config: %d", rec.Code)
	}
	if rec := e.doHost(http.MethodGet, "/api/runtime/status", "", "[::1]:8099", nil); rec.Code != 200 {
		t.Errorf("[::1]:8099 status: %d %s", rec.Code, rec.Body)
	}

	// A cross-site page may make this browser POST here; Origin is what
	// refuses it. Same-origin and originless pass, reads are not checked.
	if rec := e.doHost(http.MethodPost, "/api/runtime/test", "", "127.0.0.1",
		map[string]string{"Origin": "http://evil.example"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST: %d %s", rec.Code, rec.Body)
	}
	if rec := e.doHost(http.MethodPost, "/api/runtime/test", "", "127.0.0.1", nil); rec.Code != 200 {
		t.Errorf("originless POST: %d %s", rec.Code, rec.Body)
	}
	if rec := e.doHost(http.MethodPost, "/api/runtime/test", "{}", "127.0.0.1",
		map[string]string{"Origin": "http://127.0.0.1"}); rec.Code != 200 {
		t.Errorf("same-origin POST: %d %s", rec.Code, rec.Body)
	}
	if rec := e.doHost(http.MethodGet, "/api/runtime/status", "", "127.0.0.1",
		map[string]string{"Origin": "http://evil.example"}); rec.Code != 200 {
		t.Errorf("cross-origin GET: %d", rec.Code)
	}
}

// ---------------------------------------------------------------- standalone

// Without a sender the runtime endpoints refuse, the configuration API is
// whole, and the import preview answers without a queue count.
func TestRuntimeStandaloneRefuses(t *testing.T) {
	e := newRuntimeStandalone(t)

	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/runtime/status"},
		{http.MethodPost, "/api/runtime/test"},
		{http.MethodGet, "/api/runtime/test/webtest-0000000000000000"},
		{http.MethodDelete, "/api/runtime/test/webtest-0000000000000000"},
	} {
		rec := e.do(c.method, c.path, "")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "standalone") {
			t.Errorf("%s %s: %d %s, want a 409 naming the standalone mode", c.method, c.path, rec.Code, rec.Body)
		}
	}

	// The configuration half is unchanged.
	if rec := e.do(http.MethodGet, "/api/info", ""); rec.Code != 200 {
		t.Errorf("info: %d %s", rec.Code, rec.Body)
	}
	e.seedChannel("中转", "webhook", "ALERT_WEBHOOK_URL", "https://example.invalid/x")
	archive := e.exportArchive(t)
	next := e.store.Current().Clone()
	next.Channels[0].Config["ALERT_WEBHOOK_URL"] = "https://example.invalid/y"
	if err := e.store.Save(next, e.store.Digest(), "move"); err != nil {
		t.Fatal(err)
	}
	rec := e.upload("/api/import/preview", archive, nil)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	var p struct {
		Affected   []json.RawMessage `json:"affected"`
		QueueCount *int              `json:"queue_count"`
	}
	e.decode(rec, &p)
	if len(p.Affected) == 0 || p.QueueCount != nil {
		t.Errorf("standalone preview = %s, want affected with a null queue_count", rec.Body)
	}
}

// ---------------------------------------------------------------- status

func TestRuntimeStatus(t *testing.T) {
	e := newRuntimeAPI(t, rtOpts{})
	e.res.round(context.Background())

	rec := e.do(http.MethodGet, "/api/runtime/status", "")
	if rec.Code != 200 {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}
	var doc struct {
		Version    string `json:"version"`
		ConfigDir  string `json:"config_dir"`
		AlertsFile string `json:"alerts_file"`
		StateFile  string `json:"state_file"`
		Pending    int    `json:"pending"`
		Channels   []struct {
			ID      int    `json:"id"`
			Name    string `json:"name"`
			Type    string `json:"type"`
			Enabled bool   `json:"enabled"`
		} `json:"channels"`
	}
	e.decode(rec, &doc)
	if doc.Version != version || doc.ConfigDir != e.dir || doc.AlertsFile != e.alerts || doc.StateFile != e.res.stateFile {
		t.Errorf("status scalars = %s", rec.Body)
	}
	if len(doc.Channels) != 1 || doc.Channels[0].ID != 1 || doc.Channels[0].Type != "file" || !doc.Channels[0].Enabled {
		t.Errorf("status channels = %s", rec.Body)
	}
}

// ---------------------------------------------------------------- test alert: the real path

// The whole path: the test alert lands in the real alerts file, the sender's
// round reads it, the rules pass it through, and the channel delivers it.
func TestRuntimeTestAlertFollowsRealPath(t *testing.T) {
	e := newRuntimeAPI(t, rtOpts{running: true})

	id := e.postTest("hello trace")

	data, err := os.ReadFile(e.alerts)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], id) {
		t.Fatalf("alerts file = %q, want one line carrying %s", data, id)
	}
	var alert struct {
		Src    string `json:"src"`
		Kind   string `json:"kind"`
		TestID string `json:"test_id"`
		Msg    string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &alert); err != nil {
		t.Fatalf("test line %q: %v", lines[0], err)
	}
	if alert.Src != "alert-web" || alert.Kind != "test" || alert.TestID != id || alert.Msg != "hello trace" {
		t.Fatalf("test line = %q", lines[0])
	}

	done, events := e.trace(id, "10")
	if !done {
		t.Fatalf("trace not done: %+v", events)
	}
	if !hasEvent(events, "read", "kind") || !hasEvent(events, "channel", "channel 1") || !hasEvent(events, "channel", "sent") {
		t.Fatalf("trace = %+v, want read, the channel queueing and sent", events)
	}

	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, filepath.Join(e.dir, "one.log"))) == 1 },
		"the test alert was not delivered")
	if got := sentLines(t, filepath.Join(e.dir, "one.log"))[0]; !strings.Contains(got, "hello trace") {
		t.Fatalf("delivered %q", got)
	}
}

// A filter rule stops the test alert, and the trace says which rule and why.
func TestRuntimeTestAlertShowsFilterReason(t *testing.T) {
	e := newRuntimeAPI(t, rtOpts{
		rules:   `[{"when": "kind=\"test\"", "action": "filter"}]`,
		running: true,
	})

	id := e.postTest("")
	done, events := e.trace(id, "10")
	if !done {
		t.Fatalf("a filtered trace never finished: %+v", events)
	}
	if !hasEvent(events, "rule", "filtered by rule 1") {
		t.Fatalf("no filter reason in %+v", events)
	}
	if lines := sentLines(t, filepath.Join(e.dir, "one.log")); len(lines) != 0 {
		t.Fatalf("a filtered test alert was delivered: %v", lines)
	}
}

// An aggregate rule absorbs the test alert into its window: the trace says
// so and stays open — the alert's fate is not final until the window decides
// — and the second alert crosses the threshold and derives the burst alert.
func TestRuntimeTestAlertWaitsInAggregation(t *testing.T) {
	e := newRuntimeAPI(t, rtOpts{
		aggs:    `[{"type":"window_burst","name":"burst","when":"kind=\"test\"","window":"5m","threshold":2}]`,
		running: true,
	})

	first := e.postTest("")
	done, events := e.trace(first, "2")
	if done {
		t.Fatalf("an absorbed test alert finished early: %+v", events)
	}
	if !hasEvent(events, "aggregate", "absorbed by burst") {
		t.Fatalf("no absorption reason in %+v", events)
	}

	second := e.postTest("")
	done, events = e.trace(second, "10")
	if !done {
		t.Fatalf("the triggering alert's trace never finished: %+v", events)
	}
	if !hasEvent(events, "aggregate", "derived alert") || !hasEvent(events, "channel", "sent") {
		t.Fatalf("trace = %+v, want the derived alert delivered", events)
	}
	// The first trace stays open: it was absorbed and owes no outcome.
	if done, _ := e.trace(first, ""); done {
		t.Fatal("the absorbed first alert's trace finished")
	}
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, filepath.Join(e.dir, "one.log"))) == 1 },
		"the derived burst alert was not delivered")
}

// A failing channel shows its attempts in the trace: the alert queues, the
// failed attempts are recorded as they happen, and the recovery delivers.
func TestRuntimeTestAlertShowsRetry(t *testing.T) {
	var mu sync.Mutex
	var got []string
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		attempts++
		fail := attempts <= 2
		if !fail {
			got = append(got, string(b))
		}
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	e := newRuntimeAPI(t, rtOpts{
		settings: `{"retry_backoff_sec":0,"retry_backoff_max_sec":0,"fail_alert_after":0}`,
		channels: hookChannelConf(1, srv.URL),
		running:  true,
	})

	id := e.postTest("")
	// The first failed attempt is already an outcome: done closes there, and
	// the events grow as the retries run.
	if done, events := e.trace(id, "10"); !done || !hasEvent(events, "channel", "will retry") {
		t.Fatalf("trace = done %v, %+v; want a failed attempt recorded", done, events)
	}
	waitFor(t, 10*time.Second, func() bool {
		_, events := e.trace(id, "")
		return hasEvent(events, "channel", "sent")
	}, "the trace never recorded the delivery")
	_, events := e.trace(id, "")
	if !hasEvent(events, "channel", "queued") {
		t.Fatalf("trace = %+v, want the queueing event", events)
	}
	if n := hookCount(&mu, &got); n != 1 {
		t.Fatalf("the recovering target received %d message(s), want 1", n)
	}
}

// ---------------------------------------------------------------- trace query

func TestRuntimeTestQueryWaitAndCancel(t *testing.T) {
	e := newRuntimeAPI(t, rtOpts{running: true})
	sent := filepath.Join(e.dir, "one.log")

	// A malformed body and malformed waits are 400s.
	if rec := e.do(http.MethodPost, "/api/runtime/test", `{"nope": 1}`); rec.Code != 400 {
		t.Errorf("unknown body field: %d %s", rec.Code, rec.Body)
	}
	id := e.postTest("")
	for _, v := range []string{"banana", "-1", "99"} {
		rec := e.do(http.MethodGet, "/api/runtime/test/"+id+"?wait="+v, "")
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "wait") {
			t.Errorf("wait=%s: %d %s, want 400", v, rec.Code, rec.Body)
		}
	}

	// Unknown ids are 404 on query and on cancel.
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/runtime/test/webtest-0000000000000000"},
		{http.MethodDelete, "/api/runtime/test/webtest-0000000000000000"},
	} {
		if rec := e.do(c.method, c.path, ""); rec.Code != 404 {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, rec.Code)
		}
	}

	// Without a wait the answer comes at once; the shape is whole either way.
	rec := e.do(http.MethodGet, "/api/runtime/test/"+id, "")
	if rec.Code != 200 {
		t.Fatalf("immediate query: %d %s", rec.Code, rec.Body)
	}
	var tr struct {
		ID     string `json:"id"`
		Events []TraceEvent
	}
	e.decode(rec, &tr)
	if tr.ID != id || tr.Events == nil {
		t.Errorf("immediate answer = %s", rec.Body)
	}

	// The long poll reaches done, the cancel stops the tracking, and the id
	// is gone afterwards.
	if done, _ := e.trace(id, "10"); !done {
		t.Fatal("the trace never finished")
	}
	if rec := e.do(http.MethodDelete, "/api/runtime/test/"+id, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(http.MethodGet, "/api/runtime/test/"+id, ""); rec.Code != 404 {
		t.Errorf("after cancel: %d, want 404", rec.Code)
	}

	// A canceled request does not hold the handler for its whole wait.
	other := e.postTest("")
	req := httptest.NewRequest(http.MethodGet, "/api/runtime/test/"+other+"?wait=10", nil)
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	cancel()
	recorder := httptest.NewRecorder()
	handled := make(chan struct{})
	go func() {
		e.h.ServeHTTP(recorder, req)
		close(handled)
	}()
	select {
	case <-handled:
	case <-time.After(time.Second):
		t.Fatal("a canceled wait did not return")
	}
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent)) >= 2 }, "the alerts were not delivered")
}

// ---------------------------------------------------------------- concurrency

// Simultaneous test alerts each get their own marker, land as their own
// line, and every trace reaches its delivery. Run with -race.
func TestRuntimeTestAlertConcurrent(t *testing.T) {
	e := newRuntimeAPI(t, rtOpts{running: true})
	const n = 8

	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := e.do(http.MethodPost, "/api/runtime/test", "")
			if rec.Code != 200 {
				t.Errorf("post %d: %d %s", i, rec.Code, rec.Body)
				return
			}
			var reply struct {
				ID string `json:"id"`
			}
			json.Unmarshal(rec.Body.Bytes(), &reply)
			ids[i] = reply.ID
		}(i)
	}
	wg.Wait()

	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			t.Fatalf("ids are not unique: %v", ids)
		}
		seen[id] = true
	}
	data, err := os.ReadFile(e.alerts)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != n {
		t.Fatalf("alerts file holds %d lines, want %d", len(lines), n)
	}
	for _, id := range ids {
		found := 0
		for _, l := range lines {
			if strings.Contains(l, id) {
				found++
			}
		}
		if found != 1 {
			t.Errorf("marker %s appears %d time(s)", id, found)
		}
		if done, events := e.trace(id, "10"); !done || !hasEvent(events, "channel", "sent") {
			t.Errorf("trace %s: done=%v events=%+v", id, done, events)
		}
	}
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, filepath.Join(e.dir, "one.log"))) == n },
		"not every test alert was delivered")
}

// ---------------------------------------------------------------- import confirm

// The confirmed clear takes exactly the old targets the preview counted:
// before the sender's next round the old queue is still its configured one,
// and neither the same numeric id's new target nor another channel's queue
// is touched. The clear is durable before the reply goes out.
func TestRuntimeImportConfirmClearsOnlyOldTargets(t *testing.T) {
	var mu sync.Mutex
	var gotNew, gotOther []string
	srvOld := hookServer(t, new([]string), &mu, 0, http.StatusOK) // the old target, hit by nothing
	srvNew := hookServer(t, &gotNew, &mu, 0, http.StatusOK)
	srvOther := hookServer(t, &gotOther, &mu, 0, http.StatusOK)

	oldFp := channelFingerprint(conf.Channel{ID: 1, Type: "webhook",
		Config: map[string]string{"ALERT_WEBHOOK_URL": srvOld.URL}})
	otherFp := channelFingerprint(conf.Channel{ID: 2, Type: "webhook",
		Config: map[string]string{"ALERT_WEBHOOK_URL": srvOther.URL}})
	channels := func(hook1 string) string {
		return fmt.Sprintf(`{"next_id":3,"channels":[`+
			`{"id":1,"name":"one","type":"webhook","config":{"ALERT_WEBHOOK_URL":%s}},`+
			`{"id":2,"name":"two","type":"webhook","config":{"ALERT_WEBHOOK_URL":%s}}]}`,
			jsonString(hook1), jsonString(srvOther.URL))
	}

	e := newRuntimeAPI(t, rtOpts{
		channels: channels(srvOld.URL),
		seed: func(dir string) {
			seedBacklog(t, filepath.Join(dir, ".alert-dispatch.state"), []seededQueue{
				{fp: oldFp, id: 1, texts: []string{"old-target-1", "old-target-2"}},
				{fp: otherFp, id: 2, texts: []string{"other-channel-1"}},
			})
		},
	})
	e.res.round(context.Background()) // the resident is on the old set, backlogs waiting

	archive := runtimeArchive(t, channels(srvNew.URL))

	// The preview names channel 1 and counts its backlog: two items, not
	// channel 2's.
	rec := e.upload("/api/import/preview", archive, nil)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	var p struct {
		Affected []struct {
			ID   int    `json:"id"`
			Kind string `json:"kind"`
		} `json:"affected"`
		QueueCount *int `json:"queue_count"`
	}
	e.decode(rec, &p)
	if len(p.Affected) != 1 || p.Affected[0].ID != 1 || p.Affected[0].Kind != "changed" ||
		p.QueueCount == nil || *p.QueueCount != 2 {
		t.Fatalf("preview = %s", rec.Body)
	}

	// Applying without confirm is refused with the same facts.
	rec = e.upload("/api/import/apply", archive, map[string]string{"base": e.digest()})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "confirm") {
		t.Fatalf("apply without confirm: %d %s", rec.Code, rec.Body)
	}

	// Confirmed: exactly the old-target items go, and the state file on disk
	// no longer holds them before the reply is even written.
	rec = e.upload("/api/import/apply", archive, map[string]string{"base": e.digest(), "confirm": "1"})
	if rec.Code != 200 {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	var applied struct {
		QueueCleared *int `json:"queue_cleared"`
		Affected     []struct {
			ID int `json:"id"`
		} `json:"affected"`
	}
	e.decode(rec, &applied)
	if applied.QueueCleared == nil || *applied.QueueCleared != 2 || len(applied.Affected) != 1 {
		t.Fatalf("apply reply = %s", rec.Body)
	}
	data, err := os.ReadFile(e.res.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	state := string(data)
	if strings.Contains(state, "old-target-1") || strings.Contains(state, "old-target-2") {
		t.Fatal("the cleared backlog is still in the state file")
	}
	if !strings.Contains(state, "other-channel-1") {
		t.Fatal("another channel's queue was cleared with the affected one")
	}

	// The cleared backlog never went anywhere: not to the new target of the
	// same numeric id (防同号误投), not to the untouched channel (误清其他队列).
	if n := hookCount(&mu, &gotNew); n != 0 {
		t.Errorf("the new target received %d message(s)", n)
	}
	if n := hookCount(&mu, &gotOther); n != 0 {
		t.Errorf("the other channel received %d message(s)", n)
	}

	// The next round picks the imported set up and nothing is left orphaned;
	// channel 2's backlog is still waiting, due later.
	e.res.round(context.Background())
	s := e.res.Status().(*ResidentStatus)
	if len(s.Orphans) != 0 {
		t.Errorf("orphans after the reload: %+v", s.Orphans)
	}
	if s.Pending != 1 {
		t.Errorf("pending %d, want channel 2's single item", s.Pending)
	}
}

// A restore puts an old target back and clears the queues that do not match
// it: the ones the earlier change left orphaned, counted and confirmed.
func TestRuntimeRestoreConfirmClearsOrphans(t *testing.T) {
	var mu sync.Mutex
	var gotB []string
	srvB := hookServer(t, &gotB, &mu, 0, http.StatusOK)
	srvC := hookServer(t, new([]string), &mu, 0, http.StatusOK)
	oldFp := channelFingerprint(conf.Channel{ID: 1, Type: "webhook",
		Config: map[string]string{"ALERT_WEBHOOK_URL": "https://example.invalid/old"}})

	e := newRuntimeAPI(t, rtOpts{
		channels: hookChannelConf(1, srvB.URL),
		seed: func(dir string) {
			seedBacklog(t, filepath.Join(dir, ".alert-dispatch.state"), []seededQueue{
				{fp: oldFp, id: 1, texts: []string{"orphan-1", "orphan-2"}},
			})
		},
	})
	e.res.round(context.Background())
	if s := e.res.Status().(*ResidentStatus); len(s.Orphans) != 1 || s.Orphans[0].Lines != 2 {
		t.Fatalf("orphans before the changes: %+v", s.Orphans)
	}

	// Two saves: one so a backup exists, one that moves the target away from
	// it. Restoring the second-newest version puts the target back.
	body, err := json.Marshal(map[string]any{
		"base": e.digest(), "settings": map[string]string{"tz": "Asia/Shanghai"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := e.do(http.MethodPut, "/api/settings", string(body)); rec.Code != 200 {
		t.Fatalf("first save: %d %s", rec.Code, rec.Body)
	}
	body, err = json.Marshal(map[string]any{
		"base": e.digest(),
		"channels": []map[string]any{{
			"id": 1, "name": "one", "type": "webhook",
			"config": map[string]string{"ALERT_WEBHOOK_URL": srvC.URL},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := e.do(http.MethodPut, "/api/channels", string(body)); rec.Code != 200 {
		t.Fatalf("move: %d %s", rec.Code, rec.Body)
	}

	rec := e.do(http.MethodGet, "/api/backups", "")
	var list struct {
		Backups []struct {
			Name string `json:"name"`
		} `json:"backups"`
	}
	e.decode(rec, &list)
	if len(list.Backups) < 2 {
		t.Fatalf("backups = %s", rec.Body)
	}
	name := list.Backups[0].Name // the state just before the move: channel 1 → srvB

	rec = e.do(http.MethodGet, "/api/backups/"+name, "")
	var preview struct {
		Affected []struct {
			ID int `json:"id"`
		} `json:"affected"`
		QueueCount *int `json:"queue_count"`
	}
	e.decode(rec, &preview)
	if len(preview.Affected) != 1 || preview.Affected[0].ID != 1 || preview.QueueCount == nil || *preview.QueueCount != 2 {
		t.Fatalf("restore preview = %s", rec.Body)
	}

	rec = e.do(http.MethodPost, "/api/backups/"+name+"/restore", `{"base": "`+e.digest()+`"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "confirm") {
		t.Fatalf("restore without confirm: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodPost, "/api/backups/"+name+"/restore", `{"base": "`+e.digest()+`", "confirm": true}`)
	if rec.Code != 200 {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	var restored struct {
		QueueCleared *int `json:"queue_cleared"`
	}
	e.decode(rec, &restored)
	if restored.QueueCleared == nil || *restored.QueueCleared != 2 {
		t.Fatalf("restore reply = %s", rec.Body)
	}

	data, err := os.ReadFile(e.res.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "orphan-1") || strings.Contains(string(data), "orphan-2") {
		t.Fatal("the cleared orphan backlog is still in the state file")
	}
	if n := hookCount(&mu, &gotB); n != 0 {
		t.Errorf("the restored target received %d message(s)", n)
	}
	e.res.round(context.Background())
	s := e.res.Status().(*ResidentStatus)
	if len(s.Orphans) != 0 || s.Pending != 0 {
		t.Fatalf("after the restore: orphans %+v pending %d", s.Orphans, s.Pending)
	}
}
