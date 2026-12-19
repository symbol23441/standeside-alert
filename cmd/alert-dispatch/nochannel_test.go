package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With no channel the dispatcher still reads new lines and moves the cursor past
// them, so a channel added later does not get the backlog. It says so in the log.
func TestNoChannelMovesCursorAndSaysSo(t *testing.T) {
	dir := t.TempDir()
	cfg = config{
		alertsFile: filepath.Join(dir, "alerts.ndjson"),
		stateFile:  filepath.Join(dir, ".alert-dispatch.state"),
		sentLog:    filepath.Join(dir, "alerts-sent.log"),
		batchMax:   500, maxMsgBytes: 4000,
	}
	chans = nil
	t.Cleanup(func() { chans = nil })
	tally.failed, tally.lastErr = 0, nil // left over from other tests
	t.Setenv("ALERT_CHANNEL", "")
	t.Setenv("ALERT_RULES", "")
	t.Setenv("ALERT_TZ", "")
	line := `{"src":"a","kind":"b"}` + "\n"
	if err := os.WriteFile(cfg.alertsFile, []byte(line+line), 0o666); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := withStderr(&stderr, run); code != 0 {
		t.Fatalf("run() = %d, want 0; stderr: %s", code, stderr.String())
	}
	if st, err := loadState(); err != nil || st.Offset != int64(2*len(line)) {
		t.Fatalf("cursor at %d (err %v), want %d", st.Offset, err, 2*len(line))
	}
	if !strings.Contains(stderr.String(), "no channel configured; 2 line(s) not sent") {
		t.Fatalf("log does not say no channel: %q", stderr.String())
	}
	if _, err := os.Stat(cfg.sentLog); !os.IsNotExist(err) {
		t.Fatal("a sent log was written with no channel")
	}
}

// --test with no channel fails and says why, instead of reporting nothing sent as success.
func TestTestSendNeedsAChannel(t *testing.T) {
	chans = nil
	t.Cleanup(func() { chans = nil })
	t.Setenv("ALERT_CHANNEL", "")
	var stderr bytes.Buffer
	if code := withStderr(&stderr, func() int { return sendTest("") }); code != 1 {
		t.Fatalf("sendTest = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "ALERT_CHANNEL is empty") {
		t.Fatalf("stderr: %q", stderr.String())
	}
}

// The page's preview send with no channel answers 400 and says to add one.
func TestPreviewSendNeedsAChannel(t *testing.T) {
	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	os.WriteFile(path, []byte("ALERT_CHANNEL=\n"), 0o600)
	t.Setenv("ALERT_ENV_FILE", path)
	t.Setenv("ALERT_CHANNEL", "")
	rec := e.do(t, http.MethodPost, "/api/preview/send", `{"src":"a"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "还没有渠道") {
		t.Fatalf("got %d %q", rec.Code, rec.Body)
	}
}
