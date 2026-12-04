package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// replayCase is one golden input under testdata/replay.
type replayCase struct {
	name string // prefix of <name>.ndjson, <name>.aggregates.json, <name>.want
}

func replayDir(t *testing.T) string {
	t.Helper()
	return filepath.Join("testdata", "replay")
}

// loadReplayAggregates points cfg.aggFile at the case's rules and loads them.
func loadReplayAggregates(t *testing.T, name string) {
	t.Helper()
	cfg.aggFile = filepath.Join(replayDir(t), name+".aggregates.json")
	if err := loadAggregates(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { aggs = nil; cfg.aggFile = "" })
}

// runReplayFile replays the case's ndjson with extra and returns stdout.
func runReplayFile(t *testing.T, name string, extra time.Duration) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(replayDir(t), name+".ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	if code := replay(bytes.NewReader(data), extra, &out, &errw); code != 0 {
		t.Fatalf("replay = %d, err %s", code, errw.String())
	}
	if errw.Len() != 0 {
		t.Fatalf("stderr: %s", errw.String())
	}
	return out.String()
}

func TestReplayGolden(t *testing.T) {
	cfg.rulesFile = ""
	for _, name := range []string{"ws", "rest", "chain"} {
		t.Run(name, func(t *testing.T) {
			rules = nil
			loadReplayAggregates(t, name)
			got := runReplayFile(t, name, 0)
			want, err := os.ReadFile(filepath.Join(replayDir(t), name+".want"))
			if err != nil {
				t.Fatal(err)
			}
			// The derived alert's host is this machine's name. The golden files
			// write HOST for it, so the comparison does not depend on where it runs.
			host, _ := os.Hostname()
			got = strings.ReplaceAll(got, `"host":"`+host+`"`, `"host":"HOST"`)
			if got != string(want) {
				t.Fatalf("replay output\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestReplayFor(t *testing.T) {
	rules = nil
	cfg.rulesFile = ""
	loadReplayAggregates(t, "ws")
	got := runReplayFile(t, "ws", 25*time.Minute)
	if !strings.Contains(got, `"reminder":1`) || !strings.Contains(got, `"reminder":2`) {
		t.Fatalf("no reminder 1 and 2:\n%s", got)
	}
}

func TestReplayWithRules(t *testing.T) {
	loadReplayAggregates(t, "rest")

	loadRulesJSON(t, `[{"when":"kind=\"rest_failed_burst\"","action":"render","template":"b.tmpl"}]`,
		map[string]string{"b.tmpl": "REST x${count}"})
	got := runReplayFile(t, "rest", 0)
	if !strings.Contains(got, "\n  REST x3\n") {
		t.Fatalf("rendered message missing:\n%s", got)
	}

	loadRulesJSON(t, `[{"when":"kind=\"rest_failed_burst\"","action":"filter"}]`, nil)
	got = runReplayFile(t, "rest", 0)
	if !strings.Contains(got, ", filtered by rule 1\n") {
		t.Fatalf("filter suffix missing:\n%s", got)
	}
	// A filtered derived alert has no message under it.
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "filtered by rule 1") {
			continue
		}
		if strings.HasPrefix(line, "  ") && strings.Contains(line, "rest_failed_burst") {
			t.Fatalf("filtered derived alert still has a message:\n%s", got)
		}
	}
}

func TestReplayWithoutTS(t *testing.T) {
	cfg.aggFile = ""
	cfg.rulesFile = ""
	aggs = nil
	rules = nil
	in := strings.NewReader("{\"kind\":\"a\"}\n{\"kind\":\"b\"}\n")
	var out, errw bytes.Buffer
	if code := replay(in, 0, &out, &errw); code != 0 {
		t.Fatalf("replay = %d, err %s", code, errw.String())
	}
	got := out.String()
	if !strings.Contains(got, "[1970-01-01T00:00:00.000Z] line 1: kept") {
		t.Fatalf("first line time:\n%s", got)
	}
	if !strings.Contains(got, "line 1: kept") || !strings.Contains(got, "line 2: kept") {
		t.Fatalf("lines not kept:\n%s", got)
	}
}

func TestReplayConfigError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.aggFile = path
	cfg.rulesFile = ""
	t.Cleanup(func() { aggs = nil; cfg.aggFile = "" })
	var out, errw bytes.Buffer
	if code := replay(strings.NewReader("{}\n"), 0, &out, &errw); code != 1 {
		t.Fatalf("replay = %d, want 1", code)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout not empty: %s", out.String())
	}
	if !strings.Contains(errw.String(), "ALERT_AGGREGATES") {
		t.Fatalf("stderr %q", errw.String())
	}
}

func TestReplayTouchesNothing(t *testing.T) {
	s := &stub{name: "file"}
	setup(t, 10, s)
	dir := t.TempDir()
	cfg.alertsFile = filepath.Join(dir, "alerts.ndjson")
	cfg.stateFile = filepath.Join(dir, "state")
	cfg.sentLog = filepath.Join(dir, "alerts-sent.log")
	loadReplayAggregates(t, "ws")
	rules = nil
	cfg.rulesFile = ""

	if _, err := os.Stat(cfg.stateFile); !os.IsNotExist(err) {
		t.Fatalf("state file exists before replay: %v", err)
	}
	if _, err := os.Stat(cfg.alertsFile); !os.IsNotExist(err) {
		t.Fatalf("alerts file exists before replay: %v", err)
	}

	runReplayFile(t, "ws", 0)

	if _, err := os.Stat(cfg.stateFile); !os.IsNotExist(err) {
		t.Fatalf("state file exists after replay: %v", err)
	}
	if _, err := os.Stat(cfg.alertsFile); !os.IsNotExist(err) {
		t.Fatalf("alerts file exists after replay: %v", err)
	}
	if len(s.got) != 0 {
		t.Fatalf("stub channel got %q", s.got)
	}
}

func TestReplayWithoutAggregates(t *testing.T) {
	cfg.aggFile = ""
	cfg.rulesFile = ""
	aggs = nil
	rules = nil
	in := strings.NewReader("{\"kind\":\"a\"}\n{\"kind\":\"b\"}\n")
	var out, errw bytes.Buffer
	if code := replay(in, 0, &out, &errw); code != 0 {
		t.Fatalf("replay = %d, err %s", code, errw.String())
	}
	got := out.String()
	if !strings.HasSuffix(got, "2 line(s), 2 kept, 0 dropped, 0 derived\n") {
		t.Fatalf("summary:\n%s", got)
	}
	if !strings.Contains(got, "line 1: kept") || !strings.Contains(got, "line 2: kept") {
		t.Fatalf("not every line kept:\n%s", got)
	}
}
