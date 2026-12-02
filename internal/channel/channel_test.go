package channel

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mustGet returns the single channel env selects.
func mustGet(t *testing.T, env Env) Channel {
	t.Helper()
	list, err := Get(env)
	if err != nil || len(list) != 1 {
		t.Fatalf("Get: %d channel(s), %v", len(list), err)
	}
	return list[0]
}

func wantChannelError(t *testing.T, err error) {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("want *channel.Error, got %v", err)
	}
}

// request is one outgoing HTTP request as a channel built it.
type request struct {
	URL    string
	Header http.Header
	Body   []byte
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fake answers every outgoing HTTP request with status and reply, without touching
// the network, and records the requests so tests can check the real URLs channels build.
func fake(t *testing.T, status int, reply string) *[]request {
	var got []request
	transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, request{r.URL.String(), r.Header, body})
		return &http.Response{StatusCode: status, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
	})
	t.Cleanup(func() { transport = nil })
	return &got
}

// ---------------------------------------------------------------- registry

// An empty or unset ALERT_CHANNEL means no channel at all, not "file".
func TestEmptyMeansNoChannel(t *testing.T) {
	for _, env := range []Env{{}, {"ALERT_CHANNEL": ""}, {"ALERT_CHANNEL": " , "}} {
		list, err := Get(env)
		if err != nil || len(list) != 0 {
			t.Fatalf("Get(%v) = %d channel(s), %v; want none", env, len(list), err)
		}
	}
}

func TestSelectByNameCaseInsensitive(t *testing.T) {
	if _, ok := mustGet(t, Env{"ALERT_CHANNEL": "Feishu"}).(*Feishu); !ok {
		t.Fatal("Feishu")
	}
	if _, ok := mustGet(t, Env{"ALERT_CHANNEL": " email "}).(*Email); !ok {
		t.Fatal("email")
	}
}

func TestUnknownIsError(t *testing.T) {
	_, err := Get(Env{"ALERT_CHANNEL": "pigeon"})
	wantChannelError(t, err)
	_, err = Get(Env{"ALERT_CHANNEL": "feishu,pigeon"})
	wantChannelError(t, err)
}

func TestRegisteredNamesMatch(t *testing.T) {
	for name, ctor := range Registry {
		if got := ctor(Env{}).Name(); got != name {
			t.Errorf("Registry[%q].Name() = %q", name, got)
		}
	}
}

// Every channel but file fails cleanly, without sending anything, when its config is missing.
func TestMissingConfigIsErrorNotPanic(t *testing.T) {
	reqs := fake(t, 200, "{}")
	for _, name := range Names() {
		if name == "file" {
			continue
		}
		err := mustGet(t, Env{"ALERT_CHANNEL": name}).Send("x")
		var ce *Error
		if !errors.As(err, &ce) || !strings.Contains(err.Error(), "is required") {
			t.Errorf("%s: want missing-config error, got %v", name, err)
		}
	}
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "telegram", "ALERT_TELEGRAM_TOKEN": "t"}).Send("x"))
	if len(*reqs) != 0 {
		t.Fatalf("sent %d request(s) without config", len(*reqs))
	}
}

func TestCommaListInOrderWithoutDuplicates(t *testing.T) {
	list, err := Get(Env{"ALERT_CHANNEL": "file, Feishu,,file"})
	if err != nil || len(list) != 2 || list[0].Name() != "file" || list[1].Name() != "feishu" {
		t.Fatalf("got %v, %v", list, err)
	}
}

// ---------------------------------------------------------------- file, webhook, exec

func TestFileAppendsLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sent.log")
	c := mustGet(t, Env{"ALERT_CHANNEL": "file", "ALERT_SENT_LOG": p})
	for _, s := range []string{"a", "b"} {
		if err := c.Send(s); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(p); string(got) != "a\nb\n" {
		t.Fatalf("got %q", got)
	}
}

// Through a real local HTTP server, covering the default transport.
func TestWebhookNon2xxIsError(t *testing.T) {
	server := func(status int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	if err := mustGet(t, Env{"ALERT_CHANNEL": "webhook", "ALERT_WEBHOOK_URL": server(204)}).Send("x"); err != nil {
		t.Fatal(err)
	}
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "webhook", "ALERT_WEBHOOK_URL": server(500)}).Send("x"))
}

func TestExecGetsLineOnStdinAndEnv(t *testing.T) {
	dir := t.TempDir()
	c := mustGet(t, Env{"ALERT_CHANNEL": "exec", "OUT": dir,
		"ALERT_EXEC_COMMAND": `cat > "$OUT/stdin"; printf %s "$ALERT_TEXT" > "$OUT/env"`})
	if err := c.Send(`{"msg":"告警 $HOME"}`); err != nil {
		t.Fatal(err)
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	if string(stdin) != `{"msg":"告警 $HOME"}`+"\n" || string(env) != `{"msg":"告警 $HOME"}` {
		t.Fatalf("stdin %q env %q", stdin, env)
	}
}

func TestExecFailureCarriesOutput(t *testing.T) {
	err := mustGet(t, Env{"ALERT_CHANNEL": "exec", "ALERT_EXEC_COMMAND": "echo gateway down >&2; exit 3"}).Send("x")
	wantChannelError(t, err)
	if !strings.Contains(err.Error(), "gateway down") {
		t.Fatalf("got %v", err)
	}
}

func TestExecTimeout(t *testing.T) {
	start := time.Now()
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "exec", "ALERT_EXEC_COMMAND": "sleep 30",
		"ALERT_HTTP_TIMEOUT": "0.1"}).Send("x"))
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

// ---------------------------------------------------------------- helpers

func TestExpect(t *testing.T) {
	b := base{name: "x"}
	if b.expect(map[string]any{"code": float64(0)}, "code", 0) != nil ||
		b.expect(map[string]any{"ok": true}, "ok", true) != nil ||
		b.expect(map[string]any{"status": "success"}, "status", "success") != nil {
		t.Fatal("matching reply rejected")
	}
	for _, r := range []map[string]any{{"code": float64(1)}, {}, {"code": "0"}} {
		wantChannelError(t, b.expect(r, "code", 0))
	}
}

func TestClipBytesKeepsRunesWhole(t *testing.T) {
	if got := clipBytes("a告警", 3); got != "a" {
		t.Fatalf("got %q", got)
	}
	if got := clipBytes("a告警", 4); got != "a告" {
		t.Fatalf("got %q", got)
	}
	if got := clipBytes("abc", 10); got != "abc" {
		t.Fatalf("got %q", got)
	}
}

// Channels read by people get post-processed messages; the others always get the alert as written.
func TestForPeople(t *testing.T) {
	want := map[string]bool{
		"email": true, "feishu": true, "dingtalk": true, "wecom": true, "slack": true,
		"discord": true, "teams": true, "googlechat": true, "telegram": true,
		"ntfy": true, "gotify": true, "bark": true,
		"file": false, "webhook": false, "exec": false, "aliyunvoice": false, "tencentvms": false,
	}
	for _, name := range Names() {
		w, ok := want[name]
		if !ok {
			t.Errorf("%s: decide whether it is read by people and add it here", name)
			continue
		}
		if got := ForPeople(Registry[name](Env{})); got != w {
			t.Errorf("%s: ForPeople = %v, want %v", name, got, w)
		}
	}
}
