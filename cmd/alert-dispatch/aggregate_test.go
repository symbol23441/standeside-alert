package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loadAggregatesFile writes rules JSON to a temp file, points cfg.aggFile at it
// and loads it the way a run does.
func loadAggregatesFile(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "aggregates.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.aggFile = path
	if err := loadAggregates(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { aggs = nil; cfg.aggFile = "" })
}

// runRound writes lines into a fresh alerts file and runs one dispatch round
// against the channels already installed. The clock is now.
func runRound(t *testing.T, lines ...string) int {
	t.Helper()
	dir := t.TempDir()
	cfg.alertsFile = filepath.Join(dir, "alerts.ndjson")
	cfg.stateFile = filepath.Join(dir, "state")
	cfg.sentLog = filepath.Join(dir, "alerts-sent.log")
	cfg.rotate = false
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(cfg.alertsFile, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return run()
}

func stateText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(cfg.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestNoAggregatesChangesNothing(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	cfg.aggFile = ""
	aggs = nil

	lines := []string{`{"kind":"a"}`, `{"kind":"b"}`}
	if code := runRound(t, lines...); code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if strings.Contains(stateText(t), "aggregate") {
		t.Fatalf("state has aggregate: %s", stateText(t))
	}
	if len(s.got) != len(lines) {
		t.Fatalf("got %q, want %q", s.got, lines)
	}
	for i, line := range lines {
		if s.got[i] != line {
			t.Fatalf("line %d: got %q, want %q", i, s.got[i], line)
		}
	}
}

func TestAggregateConfigErrorLeavesCursor(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)

	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.aggFile = bad
	if code := runRound(t, `{"kind":"a"}`); code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if _, err := os.Stat(cfg.stateFile); !os.IsNotExist(err) {
		t.Fatalf("state file exists after a config error: %v", err)
	}
	if len(s.got) != 0 {
		t.Fatalf("channel got %q, want nothing", s.got)
	}

	cfg.aggFile = filepath.Join(t.TempDir(), "missing.json")
	if code := runRound(t, `{"kind":"b"}`); code != 1 {
		t.Fatalf("missing file: run() = %d, want 1", code)
	}
	if _, err := os.Stat(cfg.stateFile); !os.IsNotExist(err) {
		t.Fatalf("state file exists for a missing aggregates file: %v", err)
	}
	if len(s.got) != 0 {
		t.Fatalf("channel got %q, want nothing", s.got)
	}
}

func TestCountDerivedGoesThroughRules(t *testing.T) {
	feishu := &stub{name: "feishu"}
	call := &phone{stub{name: "phone"}}
	setup(t, 10, feishu, &call.stub)
	chans[1] = call
	loadRulesJSON(t, `[{"when":"window_burst.rule=\"burst\"","action":"render","template":"b.tmpl"}]`,
		map[string]string{"b.tmpl": "burst x${window_burst.total} ${original.kind}"})
	loadAggregatesFile(t, `[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":3,"original":"drop"}]`)

	lines := []string{
		`{"ts":"2026-12-04T05:00:00Z","kind":"f"}`,
		`{"ts":"2026-12-04T05:01:00Z","kind":"f"}`,
		`{"ts":"2026-12-04T05:02:00Z","kind":"f"}`,
	}
	now = func() time.Time { return time.Date(2026, 12, 4, 5, 3, 0, 0, time.UTC) }
	if code := runRound(t, lines...); code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if len(feishu.got) != 1 || feishu.got[0] != "burst x3 f" {
		t.Fatalf("feishu got %q, want [burst x3 f]", feishu.got)
	}
	if len(call.got) != 1 {
		t.Fatalf("phone got %d line(s), want 1: %q", len(call.got), call.got)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(call.got[0]), &m); err != nil {
		t.Fatalf("phone got non-JSON %q: %v", call.got[0], err)
	}
	if m["kind"] != "agg_window_burst_alert" {
		t.Fatalf("phone kind %v, want agg_window_burst_alert", m["kind"])
	}
}

func TestKeptOriginalComesBeforeDerived(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	loadAggregatesFile(t, `[{"type":"window_burst","name":"burst","when":"kind=\"f\"","original":"keep","threshold":3}]`)

	lines := []string{
		`{"ts":"2026-12-04T05:00:00Z","kind":"f"}`,
		`{"ts":"2026-12-04T05:01:00Z","kind":"f"}`,
		`{"ts":"2026-12-04T05:02:00Z","kind":"f"}`,
	}
	now = func() time.Time { return time.Date(2026, 12, 4, 5, 3, 0, 0, time.UTC) }
	if code := runRound(t, lines...); code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if len(s.got) != 4 {
		t.Fatalf("got %d line(s), want 4: %q", len(s.got), s.got)
	}
	for i, line := range lines {
		if s.got[i] != line {
			t.Fatalf("line %d: got %q, want the original %q", i, s.got[i], line)
		}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s.got[3]), &m); err != nil {
		t.Fatalf("derived is not JSON %q: %v", s.got[3], err)
	}
	if m["kind"] != "agg_window_burst_alert" {
		t.Fatalf("derived kind %v, want agg_window_burst_alert", m["kind"])
	}
}

func TestDerivedWithoutRuleIsSentAsJSON(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	rules = nil
	cfg.rulesFile = ""
	loadAggregatesFile(t, `[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":3,"original":"drop"}]`)

	lines := []string{
		`{"ts":"2026-12-04T05:00:00Z","kind":"f"}`,
		`{"ts":"2026-12-04T05:01:00Z","kind":"f"}`,
		`{"ts":"2026-12-04T05:02:00Z","kind":"f"}`,
	}
	now = func() time.Time { return time.Date(2026, 12, 4, 5, 3, 0, 0, time.UTC) }
	if code := runRound(t, lines...); code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if len(s.got) != 1 {
		t.Fatalf("got %d line(s), want 1: %q", len(s.got), s.got)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s.got[0]), &m); err != nil {
		t.Fatalf("derived is not JSON %q: %v", s.got[0], err)
	}
	if m["kind"] != "agg_window_burst_alert" {
		t.Fatalf("kind %v, want agg_window_burst_alert", m["kind"])
	}
}

// pairAgg is the pair rule the cross-run tests share: drop the originals.
const pairAgg = `[{"type":"pair","name":"ws_down","open":"kind=\"ws_closed\"","close":"kind=\"ws_reconnected\"","within":"5s","original":"drop"}]`

func TestPairAcrossRuns(t *testing.T) {
	t.Run("reconnect", func(t *testing.T) {
		s := &stub{name: "file"}
		setup(t, 10, s)
		loadAggregatesFile(t, pairAgg)

		closed := `{"ts":"2026-12-03T07:26:59.900Z","kind":"ws_closed"}`
		now = func() time.Time { return time.Date(2026, 12, 3, 7, 27, 0, 0, time.UTC) }
		if code := runRound(t, closed); code != 0 {
			t.Fatalf("first run() = %d, want 0", code)
		}
		if len(s.got) != 0 {
			t.Fatalf("first run delivered %q, want nothing", s.got)
		}
		if !strings.Contains(stateText(t), "aggregate") {
			t.Fatalf("state has no aggregate: %s", stateText(t))
		}

		reconn := `{"ts":"2026-12-03T07:27:00.300Z","kind":"ws_reconnected"}`
		if err := os.WriteFile(cfg.alertsFile, []byte(closed+"\n"+reconn+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		now = func() time.Time { return time.Date(2026, 12, 3, 7, 28, 0, 0, time.UTC) }
		if code := run(); code != 0 {
			t.Fatalf("second run() = %d, want 0", code)
		}
		if len(s.got) != 0 {
			t.Fatalf("second run delivered %q, want nothing", s.got)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		s := &stub{name: "file"}
		setup(t, 10, s)
		loadAggregatesFile(t, pairAgg)

		closed := `{"ts":"2026-12-03T07:26:59.900Z","kind":"ws_closed"}`
		now = func() time.Time { return time.Date(2026, 12, 3, 7, 27, 0, 0, time.UTC) }
		if code := runRound(t, closed); code != 0 {
			t.Fatalf("first run() = %d, want 0", code)
		}
		if len(s.got) != 0 {
			t.Fatalf("first run delivered %q, want nothing", s.got)
		}

		now = func() time.Time { return time.Date(2026, 12, 3, 7, 28, 0, 0, time.UTC) }
		if code := run(); code != 0 {
			t.Fatalf("second run() = %d, want 0", code)
		}
		if len(s.got) != 1 {
			t.Fatalf("second run got %d line(s), want 1: %q", len(s.got), s.got)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s.got[0]), &m); err != nil {
			t.Fatalf("derived is not JSON %q: %v", s.got[0], err)
		}
		if m["kind"] != "agg_pair_alert" {
			t.Fatalf("kind %v, want agg_pair_alert", m["kind"])
		}
	})
}

func TestTickRunsWithoutNewLines(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	loadAggregatesFile(t, pairAgg)

	closed := `{"ts":"2026-12-03T07:26:59.900Z","kind":"ws_closed"}`
	base := time.Date(2026, 12, 3, 7, 27, 0, 0, time.UTC)
	now = func() time.Time { return base }
	if code := runRound(t, closed); code != 0 {
		t.Fatalf("first run() = %d, want 0", code)
	}
	if len(s.got) != 0 {
		t.Fatalf("first run delivered %q", s.got)
	}

	// A second round a minute later, with nothing new to read, still ticks and
	// the open past its 5s within produces ws_down.
	now = func() time.Time { return base.Add(time.Minute) }
	if code := run(); code != 0 {
		t.Fatalf("second run() = %d, want 0", code)
	}
	if len(s.got) != 1 {
		t.Fatalf("second run got %d line(s), want 1: %q", len(s.got), s.got)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s.got[0]), &m); err != nil {
		t.Fatalf("derived is not JSON %q: %v", s.got[0], err)
	}
	if m["kind"] != "agg_pair_alert" {
		t.Fatalf("kind %v, want agg_pair_alert", m["kind"])
	}

	now = func() time.Time { return base.Add(2 * time.Minute) }
	if code := run(); code != 0 {
		t.Fatalf("third run() = %d, want 0", code)
	}
}

func TestBacklogDoesNotTimeOutUnreadClose(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	cfg.batchMax = 1
	loadAggregatesFile(t, pairAgg)

	closed := `{"ts":"2026-12-03T07:00:00Z","kind":"ws_closed"}`
	reconn := `{"ts":"2026-12-03T07:00:01Z","kind":"ws_reconnected"}`
	now = func() time.Time { return time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC) }
	if code := runRound(t, closed, reconn); code != 0 {
		t.Fatalf("first run() = %d, want 0", code)
	}
	if len(s.got) != 0 {
		t.Fatalf("first run delivered %q, want nothing (watermark stays at 07:00:00)", s.got)
	}
	if code := run(); code != 0 {
		t.Fatalf("second run() = %d, want 0", code)
	}
	if len(s.got) != 0 {
		t.Fatalf("second run delivered %q, want nothing", s.got)
	}
}

func TestSelfAlertAndUnparsableBypassAggregation(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	loadAggregatesFile(t, `[{"type":"window_burst","when":"","name":"all","threshold":1,"original":"drop"}]`)

	self := `{"ts":"2026-12-04T05:00:00Z","src":"alert-dispatch","kind":"dispatch_failing"}`
	bad := `not json`
	now = func() time.Time { return time.Date(2026, 12, 4, 5, 1, 0, 0, time.UTC) }
	if code := runRound(t, self, bad); code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	want := []string{self, "[unparsable] " + bad}
	if len(s.got) != len(want) {
		t.Fatalf("got %q, want %q", s.got, want)
	}
	for i, line := range want {
		if s.got[i] != line {
			t.Fatalf("line %d: got %q, want %q", i, s.got[i], line)
		}
	}
}

func TestRemovingAggregatesDropsState(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	loadAggregatesFile(t, `[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":3}]`)

	line := `{"ts":"2026-12-04T05:00:00Z","kind":"f"}`
	now = func() time.Time { return time.Date(2026, 12, 4, 5, 1, 0, 0, time.UTC) }
	if code := runRound(t, line); code != 0 {
		t.Fatalf("first run() = %d, want 0", code)
	}
	if !strings.Contains(stateText(t), "aggregate") {
		t.Fatalf("state has no aggregate after the first run: %s", stateText(t))
	}

	cfg.aggFile = ""
	aggs = nil
	if code := run(); code != 0 {
		t.Fatalf("second run() = %d, want 0", code)
	}
	if strings.Contains(stateText(t), "aggregate") {
		t.Fatalf("aggregate state survived an unset ALERT_AGGREGATES: %s", stateText(t))
	}
}

func TestAggregateStateSavedWithCursor(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	loadAggregatesFile(t, `[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":3,"original":"drop"}]`)

	first := []string{
		`{"ts":"2026-12-04T05:00:00Z","kind":"f"}`,
		`{"ts":"2026-12-04T05:01:00Z","kind":"f"}`,
	}
	now = func() time.Time { return time.Date(2026, 12, 4, 5, 2, 0, 0, time.UTC) }
	if code := runRound(t, first...); code != 0 {
		t.Fatalf("first run() = %d, want 0", code)
	}
	info, err := os.Stat(cfg.alertsFile)
	if err != nil {
		t.Fatal(err)
	}
	var saved state
	if err := json.Unmarshal([]byte(stateText(t)), &saved); err != nil {
		t.Fatalf("state %s: %v", stateText(t), err)
	}
	if saved.Offset != info.Size() {
		t.Fatalf("offset %d, want the file size %d", saved.Offset, info.Size())
	}
	if saved.Aggregate == nil || saved.Aggregate.Watermark == 0 {
		t.Fatalf("aggregate watermark not saved: %+v", saved.Aggregate)
	}
	if len(s.got) != 0 {
		t.Fatalf("first run delivered %q, want nothing yet", s.got)
	}

	// Two more matching lines, read back through loadState by the next run,
	// push the count to the threshold.
	more := first[0] + "\n" + first[1] + "\n" +
		`{"ts":"2026-12-04T05:02:00Z","kind":"f"}` + "\n" +
		`{"ts":"2026-12-04T05:03:00Z","kind":"f"}` + "\n"
	if err := os.WriteFile(cfg.alertsFile, []byte(more), 0o644); err != nil {
		t.Fatal(err)
	}
	now = func() time.Time { return time.Date(2026, 12, 4, 5, 4, 0, 0, time.UTC) }
	if code := run(); code != 0 {
		t.Fatalf("second run() = %d, want 0", code)
	}
	if len(s.got) != 1 {
		t.Fatalf("second run got %d line(s), want the derived alert: %q", len(s.got), s.got)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s.got[0]), &m); err != nil {
		t.Fatalf("derived is not JSON %q: %v", s.got[0], err)
	}
	if m["kind"] != "agg_window_burst_alert" {
		t.Fatalf("kind %v, want agg_window_burst_alert", m["kind"])
	}
}
