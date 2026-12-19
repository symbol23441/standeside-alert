package main

// The resident sender's tests: lock, state versions, delivery, crash recovery,
// hot reload, pause/resume, fingerprint isolation, concurrency, rotation,
// ticks without new lines, traces and status. Everything runs on local
// channels only: file channels and webhooks against httptest servers.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	conf "standeside-alert/internal/config"
)

// residentEnvKeys are the variables a leak from another test or the shell
// would change: the resident resolves settings against the process environment.
var residentEnvKeys = []string{
	"ALERTS_FILE", "ALERT_STATE_FILE", "ALERT_SENT_LOG", "ALERT_CHANNEL",
	"ALERT_TZ", "ALERT_RULES", "ALERT_AGGREGATES", "ALERT_CONFIG_DIR",
	"ALERT_WEBHOOK_URL", "ALERT_MIN_INTERVAL_MS", "ALERT_BATCH_MAX",
	"ALERT_RETRY_MAX", "ALERT_RETRY_BACKOFF_SEC", "ALERT_RETRY_BACKOFF_MAX_SEC",
	"ALERT_RETRY_QUEUE_MAX", "ALERT_FAIL_ALERT_AFTER", "ALERT_MAX_MSG_BYTES",
	"ALERT_ROTATE", "ALERT_ROTATE_MAX_BYTES", "ALERT_RETAIN_DAYS",
	"ALERT_COMPRESS", "ALERT_HTTP_TIMEOUT", "ALERT_WEB_LISTEN", "ALERT_WEB_TOKEN",
}

func cleanResidentEnv(t *testing.T) {
	t.Helper()
	for _, k := range residentEnvKeys {
		clearEnv(t, k)
	}
}

// writeConf writes a whole configuration set into dir and opens a store on it.
func writeConf(t *testing.T, dir, settings, channels, rules, aggs string) *conf.Store {
	t.Helper()
	for name, body := range map[string]string{
		"settings.json": settings, "channels.json": channels,
		"rules.json": rules, "aggregates.json": aggs,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := conf.Open(conf.Options{Dir: dir})
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	return store
}

// fileChannelConf is a one-channel set: a file channel appending to path.
func fileChannelConf(path string) string {
	return fmt.Sprintf(`{"next_id":2,"channels":[{"id":1,"name":"one","type":"file","config":{"ALERT_SENT_LOG":%s}}]}`,
		jsonString(path))
}

// hookChannelConf is a one-channel set: a webhook posting to url.
func hookChannelConf(id int, url string) string {
	return fmt.Sprintf(`{"next_id":%d,"channels":[{"id":%d,"name":"hook","type":"webhook","config":{"ALERT_WEBHOOK_URL":%s}}]}`,
		id+1, id, jsonString(url))
}

// newResident builds a started-ready resident with a fast scan for tests.
func newResident(t *testing.T, store *conf.Store, alertsFile string) *Resident {
	t.Helper()
	r, err := NewResident(store, alertsFile)
	if err != nil {
		t.Fatalf("NewResident: %v", err)
	}
	r.scanEvery = 100 * time.Millisecond
	t.Cleanup(r.Close)
	return r
}

// runResident runs r until the test ends.
func runResident(t *testing.T, r *Resident) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && err != context.Canceled {
			t.Errorf("Run: %v", err)
		}
	})
}

// alertKinds parses sent-log lines as alerts and returns their kinds.
func alertKinds(t *testing.T, lines []string) []string {
	t.Helper()
	var out []string
	for _, l := range lines {
		var a struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(l), &a); err != nil {
			t.Fatalf("sent line %q: %v", l, err)
		}
		out = append(out, a.Kind)
	}
	return out
}

func waitFor(t *testing.T, d time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

// sentLines reads a sent log as its lines.
func sentLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// appendAlerts appends one JSON alert per kind, each with a fresh ts.
func appendAlerts(t *testing.T, path string, kinds ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range kinds {
		fmt.Fprintf(f, "{\"ts\": %s, \"kind\": %s}\n",
			jsonString(time.Now().UTC().Format(time.RFC3339Nano)), jsonString(kind))
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// writeStateFile writes the resident's state file as a version-1 document.
func writeStateFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------- lock and state versions

func TestResidentSingleInstanceLock(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	store := writeConf(t, dir, "{}\n", fileChannelConf(filepath.Join(dir, "one.log")), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r1, err := NewResident(store, alerts)
	if err != nil {
		t.Fatalf("first resident: %v", err)
	}
	defer r1.Close()
	_, err = NewResident(store, alerts)
	if err == nil || !strings.Contains(err.Error(), "already holds") {
		t.Fatalf("second resident: %v, want a lock error", err)
	}
	// After the first one lets go, the lock is free again.
	r1.Close()
	r2, err := NewResident(store, alerts)
	if err != nil {
		t.Fatalf("after Close: %v", err)
	}
	r2.Close()
}

func TestResidentRefusesUnversionedState(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	store := writeConf(t, dir, "{}\n", fileChannelConf(filepath.Join(dir, "one.log")), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")
	state := filepath.Join(dir, ".alert-dispatch.state")
	legacy := []byte(`{"inode": 7, "offset": 3, "consecutive_failures": 0}`)
	writeStateFile(t, state, string(legacy))

	_, err := NewResident(store, alerts)
	if err == nil || !strings.Contains(err.Error(), "versioned") {
		t.Fatalf("pre-v0.3.0 state: %v, want a refusal", err)
	}
	after, _ := os.ReadFile(state)
	if string(after) != string(legacy) {
		t.Fatal("the old state file was modified")
	}

	writeStateFile(t, state, `{"version": 9, "inode": 1}`)
	if _, err := NewResident(store, alerts); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer state: %v, want a refusal", err)
	}
	writeStateFile(t, state, `not json at all`)
	if _, err := NewResident(store, alerts); err == nil {
		t.Fatal("garbage state was accepted")
	}
	after, _ = os.ReadFile(state)
	if string(after) != "not json at all" {
		t.Fatal("an unreadable state file was modified")
	}
}

// The one-shot run refuses a versioned state file too, without touching it.
func TestOneShotRefusesVersionedState(t *testing.T) {
	dir := t.TempDir()
	cfg = config{alertsFile: filepath.Join(dir, "alerts.ndjson"), stateFile: filepath.Join(dir, "state")}
	chans = nil
	t.Cleanup(func() { chans = nil })
	versioned := `{"version": 1, "inode": 1, "offset": 0}`
	writeStateFile(t, cfg.stateFile, versioned)
	if _, err := loadState(); err == nil || !strings.Contains(err.Error(), "versioned") {
		t.Fatalf("loadState on a v1 file: %v, want a refusal", err)
	}
	after, _ := os.ReadFile(cfg.stateFile)
	if string(after) != versioned {
		t.Fatal("the versioned state file was modified")
	}
}

// ---------------------------------------------------------------- delivery and persistence

func TestResidentDeliversAndPersists(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent := filepath.Join(dir, "one.log")
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "a", "b")

	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent)) == 2 }, "two alerts were not delivered")
	if kinds := alertKinds(t, sentLines(t, sent)); !reflect.DeepEqual(kinds, []string{"a", "b"}) {
		t.Fatalf("sent %v, want [a b] in order", kinds)
	}
	waitFor(t, 2*time.Second, func() bool {
		data, _ := os.ReadFile(r.stateFile)
		return strings.Contains(string(data), `"version":1`)
	}, "state file has no version")

	s := r.Status().(*ResidentStatus)
	if s.Cursor.Offset != fileSize(alerts) {
		t.Fatalf("cursor %d, want %d (past both alerts)", s.Cursor.Offset, fileSize(alerts))
	}
	if s.Pending != 0 || s.Retrying != 0 {
		t.Fatalf("pending %d retrying %d, want 0", s.Pending, s.Retrying)
	}
	if s.Channels == nil || len(s.Channels) != 1 || s.Channels[0].Sent != 2 {
		t.Fatalf("status channels: %+v", s.Channels)
	}
	// The status serializes whole.
	if _, err := json.Marshal(s); err != nil {
		t.Fatalf("status does not marshal: %v", err)
	}
}

// A queue that a completed round persisted is delivered after a restart, and
// a message that was sent but not confirmed is delivered again: at-least-once.
func TestResidentCrashRecovery(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent := filepath.Join(dir, "one.log")
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	fp := channelFingerprint(conf.Channel{ID: 1, Type: "file", Config: map[string]string{"ALERT_SENT_LOG": sent}})
	writeStateFile(t, filepath.Join(dir, ".alert-dispatch.state"),
		fmt.Sprintf(`{"version":1,"inode":0,"offset":0,"retry":{%q:{"id":1,"queue":[{"text":"seeded-backlog","attempts":0,"next":0}]}}}`, fp))

	r := newResident(t, store, alerts)
	runResident(t, r)
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent)) == 1 }, "seeded backlog was not delivered")
	waitFor(t, 2*time.Second, func() bool {
		data, _ := os.ReadFile(r.stateFile)
		return !strings.Contains(string(data), "seeded-backlog")
	}, "confirmed backlog still in the state file")
}

func TestResidentRepeatsAnUnconfirmedSend(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent := filepath.Join(dir, "one.log")
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	// The message was sent, the process crashed before confirming, and the
	// state file still holds it in the queue.
	fp := channelFingerprint(conf.Channel{ID: 1, Type: "file", Config: map[string]string{"ALERT_SENT_LOG": sent}})
	writeStateFile(t, filepath.Join(dir, ".alert-dispatch.state"),
		fmt.Sprintf(`{"version":1,"inode":0,"offset":0,"retry":{%q:{"id":1,"queue":[{"text":"maybe-sent","attempts":0,"next":0}]}}}`, fp))
	if err := os.WriteFile(sent, []byte("maybe-sent\n"), 0o666); err != nil {
		t.Fatal(err)
	}

	r := newResident(t, store, alerts)
	runResident(t, r)
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent)) == 2 }, "an unconfirmed send was not repeated")
}

// ---------------------------------------------------------------- hot reload

func TestResidentHotReloadAndBadConfig(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent1, sent2 := filepath.Join(dir, "one.log"), filepath.Join(dir, "two.log")
	channelsPath := filepath.Join(dir, "channels.json")
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent1), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "first")
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent1)) == 1 }, "first alert not delivered")

	// A second channel appears in the directory and takes the next alerts too.
	before := r.Status().(*ResidentStatus).ConfigDigest
	two := fmt.Sprintf(`{"next_id":3,"channels":[{"id":1,"name":"one","type":"file","config":{"ALERT_SENT_LOG":%s}},{"id":2,"name":"two","type":"file","config":{"ALERT_SENT_LOG":%s}}]}`,
		jsonString(sent1), jsonString(sent2))
	if err := os.WriteFile(channelsPath, []byte(two), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return r.Status().(*ResidentStatus).ConfigDigest != before },
		"the reloaded configuration was not picked up")
	appendAlerts(t, alerts, "second")
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent1)) == 2 && len(sentLines(t, sent2)) == 1 },
		"the reloaded configuration did not take effect")

	// A set that does not validate is an error; the previous set keeps working.
	if err := os.WriteFile(channelsPath, []byte(`{"next_id":3,"channels":[{"id":1,"name":"x","type":"nope"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return r.Status().(*ResidentStatus).ConfigError != "" },
		"the broken set was not reported")
	appendAlerts(t, alerts, "third")
	waitFor(t, 5*time.Second, func() bool {
		return len(sentLines(t, sent1)) == 3 && len(sentLines(t, sent2)) == 2
	}, "the previous set did not keep working")

	// Fixed again, the error clears.
	if err := os.WriteFile(channelsPath, []byte(two), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return r.Status().(*ResidentStatus).ConfigError == "" },
		"the config error did not clear")
}

// ---------------------------------------------------------------- pause and resume

// A disabled channel pauses: its queue stays, nothing new is taken, and on
// re-enable the original queue resumes in order.
func TestResidentDisabledPausesAndResumes(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var got []string
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		fail := down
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
	channelsPath := filepath.Join(dir, "channels.json")
	store := writeConf(t, dir,
		`{"retry_backoff_sec":0,"retry_backoff_max_sec":0,"fail_alert_after":0}`,
		hookChannelConf(1, srv.URL), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "a", "b", "c")
	waitFor(t, 5*time.Second, func() bool { return r.Status().(*ResidentStatus).Pending == 3 }, "alerts were not queued")
	waitFor(t, 2*time.Second, func() bool {
		s := r.Status().(*ResidentStatus)
		return s.Retrying >= 1 && s.Channels[0].LastError != ""
	}, "queued alerts are not marked as retrying")

	// Disabled: the queue freezes, and nothing new is taken.
	if err := os.WriteFile(channelsPath, []byte(`{"next_id":2,"channels":[{"id":1,"name":"one","type":"webhook","enabled":false,"config":{"ALERT_WEBHOOK_URL":`+jsonString(srv.URL)+`}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		s := r.Status().(*ResidentStatus)
		return !s.Channels[0].Enabled
	}, "the channel did not reload as disabled")
	appendAlerts(t, alerts, "d")
	time.Sleep(300 * time.Millisecond)
	s := r.Status().(*ResidentStatus)
	if s.Pending != 3 {
		t.Fatalf("a disabled channel took a new alert: pending %d", s.Pending)
	}
	if s.Cursor.Offset != fileSize(alerts) {
		t.Fatalf("cursor %d, want %d: the cursor must move while the only channel is disabled",
			s.Cursor.Offset, fileSize(alerts))
	}

	// Enabled again, with the target back up: the original queue resumes.
	down = false
	if err := os.WriteFile(channelsPath, []byte(hookChannelConf(1, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		return reflect.DeepEqual(hookBodyKinds(t, &mu, &got), []string{"a", "b", "c"})
	}, "the paused queue did not resume in order")
	waitFor(t, 2*time.Second, func() bool { return r.Status().(*ResidentStatus).Pending == 0 }, "pending did not drain")
}

// ---------------------------------------------------------------- fingerprint isolation

func TestResidentFingerprint(t *testing.T) {
	base := conf.Channel{ID: 2, Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "https://example.test/hook"}}
	same := conf.Channel{ID: 2, Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "https://example.test/hook"}}
	renamed := conf.Channel{ID: 2, Name: "other", Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "https://example.test/hook"}}
	moved := conf.Channel{ID: 2, Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "https://example.test/other"}}
	reid := conf.Channel{ID: 3, Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "https://example.test/hook"}}
	if channelFingerprint(base) != channelFingerprint(same) || channelFingerprint(base) != channelFingerprint(renamed) {
		t.Fatal("an unchanged target changed fingerprint")
	}
	if channelFingerprint(base) == channelFingerprint(moved) || channelFingerprint(base) == channelFingerprint(reid) {
		t.Fatal("a changed target kept the fingerprint")
	}
}

// A backlog belongs to the target it was queued for: an edited target never
// inherits it, and it sits as an orphan until DropOrphans removes it.
func TestResidentTargetChangeIsolatesBacklog(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var got1, got2 []string
	srv1 := hookServer(t, &got1, &mu, 0, http.StatusOK)
	srv2 := hookServer(t, &got2, &mu, 0, http.StatusOK)

	oldFp := channelFingerprint(conf.Channel{ID: 1, Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": srv1.URL}})
	writeStateFile(t, filepath.Join(dir, ".alert-dispatch.state"),
		fmt.Sprintf(`{"version":1,"inode":0,"offset":0,"retry":{%q:{"id":1,"queue":[{"text":"old-target-backlog","attempts":0,"next":0}]}}}`, oldFp))

	store := writeConf(t, dir, "{}\n", hookChannelConf(1, srv2.URL), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "fresh")
	waitFor(t, 5*time.Second, func() bool { return hookCount(&mu, &got2) == 1 }, "the new target got nothing")
	mu.Lock()
	n1 := len(got1)
	mu.Unlock()
	if n1 != 0 {
		t.Fatalf("the old target received %d message(s); the backlog must not follow a target change", n1)
	}

	s := r.Status().(*ResidentStatus)
	if len(s.Orphans) != 1 || s.Orphans[0].Lines != 1 || s.Orphans[0].ID != 1 {
		t.Fatalf("orphans: %+v", s.Orphans)
	}
	if n := r.DropOrphans(); n != 1 {
		t.Fatalf("DropOrphans = %d, want 1", n)
	}
	waitFor(t, 2*time.Second, func() bool { return len(r.Status().(*ResidentStatus).Orphans) == 0 }, "orphans did not clear")
	waitFor(t, 2*time.Second, func() bool {
		data, _ := os.ReadFile(r.stateFile)
		return !strings.Contains(string(data), "old-target-backlog")
	}, "the dropped orphan is still in the state file")
}

// ---------------------------------------------------------------- concurrency

// hookServer is a local webhook: it records what it got and can answer slowly.
func hookServer(t *testing.T, got *[]string, mu *sync.Mutex, delay time.Duration, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		if delay > 0 {
			time.Sleep(delay)
		}
		mu.Lock()
		*got = append(*got, string(b))
		mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func hookCount(mu *sync.Mutex, got *[]string) int {
	mu.Lock()
	defer mu.Unlock()
	return len(*got)
}

// hookBodyKinds parses each recorded webhook body's {"text": …} and returns
// the alert kind inside, so assertions do not depend on spacing.
func hookBodyKinds(t *testing.T, mu *sync.Mutex, got *[]string) []string {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	var out []string
	for _, body := range *got {
		var wrap struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(body), &wrap); err != nil {
			t.Fatalf("webhook body %q: %v", body, err)
		}
		var alert struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(wrap.Text), &alert); err != nil {
			t.Fatalf("webhook text %q: %v", wrap.Text, err)
		}
		out = append(out, alert.Kind)
	}
	return out
}

// A slow channel must not hold up a fast one: the fast channel gets every
// alert while the slow one is still working through its own queue.
func TestResidentSlowChannelDoesNotBlockOthers(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var fastGot, slowGot []string
	fast := hookServer(t, &fastGot, &mu, 0, http.StatusOK)
	slow := hookServer(t, &slowGot, &mu, 400*time.Millisecond, http.StatusOK)

	channels := fmt.Sprintf(`{"next_id":3,"channels":[`+
		`{"id":1,"name":"fast","type":"webhook","config":{"ALERT_WEBHOOK_URL":%s}},`+
		`{"id":2,"name":"slow","type":"webhook","config":{"ALERT_WEBHOOK_URL":%s}}]}`,
		jsonString(fast.URL), jsonString(slow.URL))
	store := writeConf(t, dir, "{}\n", channels, "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "a", "b", "c", "d", "e", "f")

	// The fast channel is done long before the slow one can be.
	waitFor(t, 3*time.Second, func() bool { return hookCount(&mu, &fastGot) == 6 }, "the fast channel was held up")
	mu.Lock()
	slowNow := len(slowGot)
	mu.Unlock()
	if slowNow >= 6 {
		t.Log("slow channel already finished; test is weaker than intended")
	}

	// Both end up with all six, each in its own order.
	waitFor(t, 10*time.Second, func() bool {
		return hookCount(&mu, &fastGot) == 6 && hookCount(&mu, &slowGot) == 6
	}, "the slow channel never caught up")
	for _, name := range []string{"fast", "slow"} {
		got := hookBodyKinds(t, &mu, &fastGot)
		if name == "slow" {
			got = hookBodyKinds(t, &mu, &slowGot)
		}
		if !reflect.DeepEqual(got, []string{"a", "b", "c", "d", "e", "f"}) {
			t.Fatalf("%s got %v", name, got)
		}
	}
}

// A channel that fails keeps its order: everything retries through the same
// queue head, and what finally goes out preserves the original sequence.
func TestResidentRetriesInOrder(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var got []string
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		attempts++
		fail := attempts <= 3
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

	store := writeConf(t, dir,
		`{"retry_backoff_sec":0,"retry_backoff_max_sec":0,"fail_alert_after":0}`,
		hookChannelConf(1, srv.URL), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "one", "two", "three", "four")
	waitFor(t, 10*time.Second, func() bool { return hookCount(&mu, &got) == 4 }, "not everything was delivered")
	if kinds := hookBodyKinds(t, &mu, &got); !reflect.DeepEqual(kinds, []string{"one", "two", "three", "four"}) {
		t.Fatalf("out of order: %v", kinds)
	}
}

// ---------------------------------------------------------------- self alert

func TestResidentSelfAlert(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	srv := hookServer(t, new([]string), &sync.Mutex{}, 0, http.StatusInternalServerError)
	store := writeConf(t, dir,
		`{"retry_backoff_sec":0,"retry_backoff_max_sec":0,"fail_alert_after":1}`,
		hookChannelConf(1, srv.URL), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "boom")
	waitFor(t, 10*time.Second, func() bool {
		data, _ := os.ReadFile(alerts)
		return strings.Contains(string(data), "dispatch_failing")
	}, "no self-alert was written after repeated failures")
}

// ---------------------------------------------------------------- no channels

func TestResidentNoChannelsCursorStillMoves(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	store := writeConf(t, dir, "{}\n", `{"next_id":1,"channels":[]}`, "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	line := `{"ts": "` + time.Now().UTC().Format(time.RFC3339Nano) + `", "kind": "x"}`
	if err := os.WriteFile(alerts, []byte(line+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		s := r.Status().(*ResidentStatus)
		return s.Cursor.Offset == int64(len(line)+1)
	}, "the cursor did not advance without channels")
	if _, err := os.Stat(filepath.Join(dir, "alerts-sent.log")); !os.IsNotExist(err) {
		t.Fatal("a sent log appeared with no channels")
	}
}

// ---------------------------------------------------------------- aggregation

// The aggregate clock ticks with no new lines: a pair whose close never came
// fires its timeout on a later scan, and only the derived alert is delivered.
func TestResidentTicksWithoutNewLines(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent := filepath.Join(dir, "one.log")
	aggs := `[{"type":"pair","name":"p","open":"kind=\"open\"","close":"kind=\"close\"","within":"1s","max_wait":"10s","repeat":"0"}]`
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent), "[]", aggs)
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "open")
	waitFor(t, 8*time.Second, func() bool { return len(sentLines(t, sent)) == 1 }, "the pair timeout did not fire without new lines")
	if got := sentLines(t, sent)[0]; !strings.Contains(got, `"pair":{"rule":"p"`) || strings.Contains(got, `"kind": "open"`) {
		t.Fatalf("want the pair timeout's derived alert, got %s", got)
	}
}

// Changing one aggregate rule resets only that rule: the untouched one keeps
// counting, so its second alert still crosses the threshold.
func TestResidentAggregateChangeResetsOnlyTheChangedRule(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent := filepath.Join(dir, "one.log")
	aggsPath := filepath.Join(dir, "aggregates.json")
	first := `[{"type":"window_burst","name":"a","when":"kind=\"a\"","window":"1m","threshold":2},` +
		`{"type":"window_burst","name":"b","when":"kind=\"b\"","window":"1m","threshold":2}]`
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent), "[]", first)
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	appendAlerts(t, alerts, "a")
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent)) == 0 }, "the first a-alert should be absorbed silently")

	// Only rule b changes. Rule a must keep its count.
	second := `[{"type":"window_burst","name":"a","when":"kind=\"a\"","window":"1m","threshold":2},` +
		`{"type":"window_burst","name":"b","when":"kind=\"b\"","window":"1m","threshold":5}]`
	before := r.Status().(*ResidentStatus).ConfigDigest
	if err := os.WriteFile(aggsPath, []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		return r.Status().(*ResidentStatus).ConfigDigest != before
	}, "the changed aggregates were not reloaded")

	appendAlerts(t, alerts, "a")
	waitFor(t, 5*time.Second, func() bool { return len(sentLines(t, sent)) == 1 },
		"rule a lost its count across an unrelated rule change")
	if got := sentLines(t, sent)[0]; !strings.Contains(got, "window_burst") {
		t.Fatalf("derived alert does not name its rule: %s", got)
	}
}

// ---------------------------------------------------------------- rotation

func TestResidentRotatesAndDrains(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var got []string
	srv := hookServer(t, &got, &mu, 0, http.StatusOK)
	store := writeConf(t, dir, `{"rotate_max_bytes":500}`, hookChannelConf(1, srv.URL), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	// Twenty alerts exceed the threshold; once they are delivered and the
	// cursor sits at EOF, the next round rotates the file.
	for i := 0; i < 20; i++ {
		appendAlerts(t, alerts, fmt.Sprintf("n%d", i))
	}
	waitFor(t, 8*time.Second, func() bool { return hookCount(&mu, &got) == 20 }, "alerts were not delivered")
	waitFor(t, 5*time.Second, func() bool {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "alerts.ndjson.") {
				return true
			}
		}
		return false
	}, "the alerts file did not rotate")
	if _, err := os.Stat(alerts); err != nil {
		t.Fatalf("the alerts file was not recreated: %v", err)
	}

	// A tail a writer appended after the rotation is delivered from the new
	// file, and nothing is stuck in the queues.
	appendAlerts(t, alerts, "tail")
	waitFor(t, 5*time.Second, func() bool { return hookCount(&mu, &got) == 21 }, "the tail was not delivered")
	waitFor(t, 2*time.Second, func() bool {
		s := r.Status().(*ResidentStatus)
		return s.Pending == 0
	}, "pending after rotation")
}

// ---------------------------------------------------------------- traces

func TestResidentTraceFollowsDelivery(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent := filepath.Join(dir, "one.log")
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent), "[]", "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	tr := r.Track("trace-ok-42")
	if tr == nil {
		t.Fatal("Track returned nil")
	}
	if r.Track("trace-ok-42") != nil {
		t.Fatal("a duplicate marker must yield nil")
	}
	f, _ := os.OpenFile(alerts, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	fmt.Fprintf(f, "{\"ts\": %s, \"kind\": \"probe\", \"trace\": \"trace-ok-42\"}\n",
		jsonString(time.Now().UTC().Format(time.RFC3339Nano)))
	f.Close()

	select {
	case <-tr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the trace never finished")
	}
	var read, sentEv bool
	for _, ev := range tr.Events() {
		if ev.Stage == "read" {
			read = true
		}
		if ev.Stage == "channel" && ev.Detail == "sent" {
			sentEv = true
		}
	}
	if !read || !sentEv {
		t.Fatalf("trace events: %+v", tr.Events())
	}
	tr.Close()
}

func TestResidentTraceShowsFilterReason(t *testing.T) {
	cleanResidentEnv(t)
	dir := t.TempDir()
	sent := filepath.Join(dir, "one.log")
	rules := `[{"when": "kind=\"hb\"", "action": "filter"}]`
	store := writeConf(t, dir, "{}\n", fileChannelConf(sent), rules, "[]")
	alerts := filepath.Join(dir, "alerts.ndjson")

	r := newResident(t, store, alerts)
	runResident(t, r)
	tr := r.Track("trace-hb-9")
	f, _ := os.OpenFile(alerts, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	fmt.Fprintf(f, "{\"ts\": %s, \"kind\": \"hb\", \"trace\": \"trace-hb-9\"}\n",
		jsonString(time.Now().UTC().Format(time.RFC3339Nano)))
	f.Close()
	select {
	case <-tr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the filtered trace never finished")
	}
	found := false
	for _, ev := range tr.Events() {
		if strings.Contains(ev.Detail, "filtered by rule 1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no filter reason in %+v", tr.Events())
	}
	if lines := sentLines(t, sent); len(lines) != 0 {
		t.Fatalf("a filtered alert was delivered: %v", lines)
	}
}

// ---------------------------------------------------------------- queue across restart

// The persisted queue keeps its items through a restart, fingerprints and all.
func TestResidentStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	fp := channelFingerprint(conf.Channel{ID: 5, Type: "file"})
	writeStateFile(t, path, fmt.Sprintf(
		`{"version":1,"inode":12,"offset":34,"consecutive_failures":2,"retry":{%q:{"id":5,"queue":[{"text":"x","attempts":1,"next":99},{"text":"y","attempts":0,"next":0}]}}}`, fp))
	st, err := loadResidentState(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != 1 || st.Inode != 12 || st.Offset != 34 || st.ConsecutiveFailures != 2 {
		t.Fatalf("scalars: %+v", st)
	}
	q := st.Retry[fp]
	if q == nil || q.ID != 5 || len(q.Queue) != 2 || q.Queue[0].Text != "x" || q.Queue[0].Next != 99 {
		t.Fatalf("queue: %+v", st.Retry)
	}
	if q.Queue[0].Seq != 1 || q.Queue[1].Seq != 2 {
		t.Fatalf("loaded queue was not renumbered: %+v", q.Queue)
	}
	// Round trip through save.
	if err := saveResidentState(path, st); err != nil {
		t.Fatal(err)
	}
	st2, err := loadResidentState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(st.Retry, st2.Retry) {
		t.Fatalf("round trip changed the queues: %+v vs %+v", st.Retry, st2.Retry)
	}
}
