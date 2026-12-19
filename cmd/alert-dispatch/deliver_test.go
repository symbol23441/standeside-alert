package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"standeside-alert/internal/channel"
	"standeside-alert/internal/postproc"
)

// stub is a channel that records what it got and fails while down is true.
type stub struct {
	name string
	down bool
	got  []string
}

func (s *stub) Name() string { return s.name }

func (s *stub) Send(text string) error {
	if s.down {
		return errors.New(s.name + " down")
	}
	s.got = append(s.got, text)
	return nil
}

// setup configures retry for a test: the clock is controlled by advancing *clock.
func setup(t *testing.T, retryMax int, cs ...*stub) (*time.Time, *state) {
	t.Helper()
	cfg = config{maxMsgBytes: 4000, batchMax: 500, retryMax: retryMax,
		backoffBase: time.Minute, backoffMax: 4 * time.Minute, queueMax: 100,
		stateFile: filepath.Join(t.TempDir(), "state")}
	chans = nil
	for _, c := range cs {
		chans = append(chans, channel.Channel(c))
	}
	clock := time.Unix(1_000_000, 0)
	now = func() time.Time { return clock }
	tally.failed, tally.lastErr = 0, nil
	t.Cleanup(func() { now, chans = time.Now, nil })
	st, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	return &clock, &st
}

func TestBackoffDoublesUpToMax(t *testing.T) {
	setup(t, 0)
	var got []time.Duration
	for n := 1; n <= 5; n++ {
		got = append(got, backoff(n))
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 4 * time.Minute, 4 * time.Minute}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestOnlyFailedChannelIsRetried(t *testing.T) {
	ok, bad := &stub{name: "ok"}, &stub{name: "bad", down: true}
	clock, st := setup(t, 10, ok, bad)

	deliver(st, `{"n":1}`)
	deliver(st, `{"n":2}`) // bad has a queue: appended without an attempt
	if tally.failed != 1 || len(st.Retry["bad"]) != 2 {
		t.Fatalf("failed %d, queue %v", tally.failed, st.Retry["bad"])
	}

	bad.down = false
	retryQueues(st) // not due yet: backoff is one minute
	if len(bad.got) != 0 {
		t.Fatal("retried before backoff elapsed")
	}
	*clock = clock.Add(time.Minute)
	retryQueues(st)
	if want := []string{`{"n":1}`, `{"n":2}`}; !reflect.DeepEqual(bad.got, want) || !reflect.DeepEqual(ok.got, want) {
		t.Fatalf("ok got %v, bad got %v", ok.got, bad.got)
	}
	if len(st.Retry) != 0 {
		t.Fatalf("queues left: %v", st.Retry)
	}
}

func TestRetryBacksOffAndGivesUp(t *testing.T) {
	bad := &stub{name: "bad", down: true}
	clock, st := setup(t, 3, bad)

	deliver(st, "a") // attempt 1
	deliver(st, "b")
	if st.Retry["bad"][0].Next != clock.Add(time.Minute).Unix() {
		t.Fatalf("next %v", st.Retry["bad"][0])
	}
	*clock = clock.Add(time.Minute)
	retryQueues(st) // attempt 2, next wait two minutes
	if it := st.Retry["bad"][0]; it.Attempts != 2 || it.Next != clock.Add(2*time.Minute).Unix() {
		t.Fatalf("after attempt 2: %+v", it)
	}
	*clock = clock.Add(2 * time.Minute)
	retryQueues(st) // attempt 3 = ALERT_RETRY_MAX: "a" is dropped, "b" waits for the next run
	if q := st.Retry["bad"]; len(q) != 1 || q[0].Text != "b" || q[0].Attempts != 0 {
		t.Fatalf("after giving up: %+v", q)
	}
	bad.down = false
	retryQueues(st)
	if !reflect.DeepEqual(bad.got, []string{"b"}) || len(st.Retry) != 0 {
		t.Fatalf("got %v, queues %v", bad.got, st.Retry)
	}
}

func TestRetryMaxOneMeansNoRetry(t *testing.T) {
	_, st := setup(t, 1, &stub{name: "bad", down: true})
	deliver(st, "a")
	if len(st.Retry) != 0 {
		t.Fatalf("queued %v", st.Retry)
	}
}

func TestQueueKeepsNewest(t *testing.T) {
	_, st := setup(t, 0, &stub{name: "bad", down: true})
	cfg.queueMax = 2
	for _, s := range []string{"a", "b", "c"} {
		deliver(st, s)
	}
	if q := st.Retry["bad"]; len(q) != 2 || q[0].Text != "b" || q[1].Text != "c" {
		t.Fatalf("queue %+v", q)
	}
}

func TestQueueOfRemovedChannelIsDropped(t *testing.T) {
	_, st := setup(t, 0, &stub{name: "ok"})
	st.Retry["gone"] = []retryItem{{Text: "a"}}
	retryQueues(st)
	if len(st.Retry) != 0 {
		t.Fatalf("queues %v", st.Retry)
	}
}

func TestRetryQueuesSurviveStateFile(t *testing.T) {
	_, st := setup(t, 0, &stub{name: "bad", down: true})
	deliver(st, `{"msg":"<告警>"}`)
	if err := saveState(*st); err != nil {
		t.Fatal(err)
	}
	if got, err := loadState(); err != nil || !reflect.DeepEqual(got.Retry, st.Retry) {
		t.Fatalf("loaded (%v) %+v, saved %+v", err, got.Retry, st.Retry)
	}
}

// phone is a stub that counts as a phone-call channel.
type phone struct{ stub }

func (*phone) PlacesCall() {}

// withRules loads a rules file rendering every alert with tmpl.
func withRules(t *testing.T, tmpl string) {
	t.Helper()
	loadRulesJSON(t, `[{"action":"render","template":"t.tmpl"}]`, map[string]string{"t.tmpl": tmpl})
}

// loadRulesJSON writes rules and templates and loads them the way a run does.
func loadRulesJSON(t *testing.T, body string, templates map[string]string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tmpl := range templates {
		if err := os.WriteFile(filepath.Join(dir, "templates", name), []byte(tmpl), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "rules.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.rulesFile = path
	if err := loadRules(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rules = nil })
}

// A filtered alert reaches no channel, and the cursor still moves on.
func TestFilteredAlertReachesNoChannel(t *testing.T) {
	file, hook, feishu := &stub{name: "file"}, &stub{name: "webhook"}, &stub{name: "feishu"}
	call := &phone{stub{name: "phone"}}
	_, st := setup(t, 10, file, hook, feishu, &call.stub)
	chans[3] = call
	loadRulesJSON(t, `[{"when": "kind=\"hb\"", "action": "filter"}]`, nil)

	line := `{"kind":"hb"}`
	deliver(st, line)
	for _, c := range []*stub{file, hook, feishu, &call.stub} {
		if len(c.got) != 0 {
			t.Fatalf("%s got %q, want nothing", c.name, c.got)
		}
	}
	if len(st.Retry) != 0 {
		t.Fatalf("retry queues %v, want empty", st.Retry)
	}
	if tally.failed != 0 {
		t.Fatalf("failed attempts %d, want 0", tally.failed)
	}

	// run advances the cursor for a filtered line exactly as for a delivered one.
	dir := t.TempDir()
	cfg.alertsFile = filepath.Join(dir, "alerts.ndjson")
	cfg.stateFile = filepath.Join(dir, "state")
	cfg.rotate = false
	if err := os.WriteFile(cfg.alertsFile, []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run(); code != 0 {
		t.Fatalf("run exit %d", code)
	}
	st2, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	if st2.Offset != int64(len(line)+1) {
		t.Fatalf("cursor offset %d, want %d", st2.Offset, len(line)+1)
	}
	for _, c := range []*stub{file, hook, feishu, &call.stub} {
		if len(c.got) != 0 {
			t.Fatalf("after run: %s got %q", c.name, c.got)
		}
	}
	if len(st2.Retry) != 0 {
		t.Fatalf("after run: queues %v", st2.Retry)
	}
}

// A channel that is already retrying does not grow its queue for a filtered alert.
func TestFilteredAlertNotQueuedWhileRetrying(t *testing.T) {
	p := &stub{name: "file", down: true}
	_, st := setup(t, 10, p)
	loadRulesJSON(t, `[{"when": "kind=\"heartbeat\"", "action": "filter"}]`, nil)

	deliver(st, `{"kind":"lag"}`)
	deliver(st, `{"kind":"heartbeat"}`)
	if q := st.Retry["file"]; len(q) != 1 || q[0].Text != `{"kind":"lag"}` {
		t.Fatalf("queue %+v", q)
	}
}

// A self-alert matches a filter and still reaches every channel as written.
func TestSelfAlertReachesEveryChannel(t *testing.T) {
	file, hook, feishu := &stub{name: "file"}, &stub{name: "webhook"}, &stub{name: "feishu"}
	call := &phone{stub{name: "phone"}}
	_, st := setup(t, 10, file, hook, feishu, &call.stub)
	chans[3] = call
	loadRulesJSON(t, `[{"when": "", "action": "filter"}]`, nil)
	line := `{"ts": "2026-01-01T00:00:00Z", "src": "alert-dispatch", "kind": "dispatch_failing", "consecutive_failures": 10}`
	deliver(st, line)
	for _, c := range []*stub{file, hook, feishu, &call.stub} {
		if want := []string{line}; !reflect.DeepEqual(c.got, want) {
			t.Fatalf("%s got %q, want %q", c.name, c.got, want)
		}
	}
}

// ruleMessage is the one path from a marked line to what a channel gets.
func TestRuleMessage(t *testing.T) {
	loadRulesJSON(t, `[
		{"when": "kind=\"heartbeat\"", "action": "filter"},
		{"when": "", "action": "render", "template": "t.tmpl"}
	]`, map[string]string{"t.tmpl": "[${kind}]"})

	text, filtered, res := ruleMessage(`{"kind":"heartbeat"}`)
	if !filtered || text != "" || res.Action != postproc.Filter || res.Rule != 0 {
		t.Fatalf("filter: text %q filtered %v res %+v", text, filtered, res)
	}
	text, filtered, res = ruleMessage(`{"kind":"lag"}`)
	if filtered || text != "[lag]" || res.Action != postproc.Render {
		t.Fatalf("render: text %q filtered %v res %+v", text, filtered, res)
	}

	self := `{"src":"alert-dispatch","kind":"dispatch_failing"}`
	text, filtered, _ = ruleMessage(self)
	if filtered || text != self {
		t.Fatalf("self-alert: text %q filtered %v", text, filtered)
	}

	cfg.maxMsgBytes = 20
	text, filtered, _ = ruleMessage(`{"kind":"` + strings.Repeat("x", 30) + `"}`)
	if filtered || !strings.Contains(text, "[truncated") {
		t.Fatalf("truncate: text %q filtered %v", text, filtered)
	}
}

// Every text channel gets the rendered message; a phone channel gets the alert JSON.
func TestEveryTextChannelGetsRendered(t *testing.T) {
	file, hook, feishu := &stub{name: "file"}, &stub{name: "webhook"}, &stub{name: "feishu"}
	call := &phone{stub{name: "phone"}}
	_, st := setup(t, 10, file, hook, feishu, &call.stub)
	chans[3] = call
	loadRulesJSON(t, `[{"when":"kind=\"a\"","action":"render","template":"t.tmpl"}]`, map[string]string{"t.tmpl": "[${kind}]"})

	line := `{"kind":"a"}`
	deliver(st, line)
	for _, c := range []*stub{file, hook, feishu} {
		if want := []string{"[a]"}; !reflect.DeepEqual(c.got, want) {
			t.Fatalf("%s got %q, want %q", c.name, c.got, want)
		}
	}
	if want := []string{line}; !reflect.DeepEqual(call.got, want) {
		t.Fatalf("phone got %q, want %q", call.got, want)
	}
}

func TestWithoutRulesEveryChannelGetsRaw(t *testing.T) {
	file, hook, feishu := &stub{name: "file"}, &stub{name: "webhook"}, &stub{name: "feishu"}
	call := &phone{stub{name: "phone"}}
	_, st := setup(t, 10, file, hook, feishu, &call.stub)
	chans[3] = call
	rules = nil
	line := `{"kind":"a"}`
	deliver(st, line)
	for _, c := range []*stub{file, hook, feishu, &call.stub} {
		if want := []string{line}; !reflect.DeepEqual(c.got, want) {
			t.Fatalf("%s got %q, want %q", c.name, c.got, want)
		}
	}
}

func TestUnparsableIsSentAsWritten(t *testing.T) {
	p := &stub{name: "file"}
	_, st := setup(t, 10, p)
	withRules(t, "${src}")
	deliver(st, mark(`{"src":`))
	if want := []string{`[unparsable] {"src":`}; !reflect.DeepEqual(p.got, want) {
		t.Fatalf("got %q", p.got)
	}
}

// The dispatcher's own failure alert is sent as written even if the rules would mangle it.
func TestSelfAlertSkipsPostProcessing(t *testing.T) {
	p := &stub{name: "file"}
	_, st := setup(t, 10, p)
	withRules(t, "${src}")
	line := `{"ts": "2026-01-01T00:00:00Z", "src": "alert-dispatch", "kind": "dispatch_failing", "consecutive_failures": 10}`
	deliver(st, line)
	if want := []string{line}; !reflect.DeepEqual(p.got, want) {
		t.Fatalf("got %q", p.got)
	}
}

// Truncation applies to the message actually sent, so a long rendering is cut, not the alert.
func TestRenderedMessageIsTruncated(t *testing.T) {
	p := &stub{name: "file"}
	_, st := setup(t, 10, p)
	cfg.maxMsgBytes = 60
	withRules(t, "${msg}${msg}${msg}")
	deliver(st, `{"msg":"`+strings.Repeat("x", 30)+`"}`)
	if len(p.got) != 1 || !strings.HasPrefix(p.got[0], strings.Repeat("x", 20)) || !strings.Contains(p.got[0], "[truncated 90 bytes]") {
		t.Fatalf("got %q", p.got)
	}
}

// A queued message is retried as it was rendered, even if the rules changed since.
func TestRetryResendsRenderedText(t *testing.T) {
	p := &stub{name: "file", down: true}
	clock, st := setup(t, 10, p)
	withRules(t, "old ${n}")
	deliver(st, `{"n":1}`)
	withRules(t, "new ${n}")
	p.down = false
	*clock = clock.Add(time.Minute)
	retryQueues(st)
	if want := []string{"old 1"}; !reflect.DeepEqual(p.got, want) {
		t.Fatalf("got %q", p.got)
	}
}
