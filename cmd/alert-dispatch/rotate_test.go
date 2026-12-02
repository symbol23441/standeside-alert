package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"standeside-alert/internal/channel"
)

// Every file channel's log is rotated, whatever ALERT_CHANNEL calls it: a bare
// "file", a numbered "file:1" on the default path, or "file:2" on its own path.
func TestEveryFileChannelLogRotates(t *testing.T) {
	dir := t.TempDir()
	alerts := filepath.Join(dir, "alerts.ndjson")
	own := filepath.Join(dir, "team.log")
	cfg = config{
		alertsFile: alerts, stateFile: filepath.Join(dir, ".state"),
		sentLog: filepath.Join(dir, "alerts-sent.log"), channel: "file:1,file:2",
		rotate: true, rotateMaxBytes: 1 << 30, retainDays: 30,
	}
	list, err := channel.Get(channel.Env{
		"ALERT_CHANNEL": cfg.channel, "ALERTS_FILE": alerts, "ALERT_SENT_LOG_2": own,
	})
	if err != nil {
		t.Fatal(err)
	}
	chans = list
	t.Cleanup(func() { chans = nil })

	yesterday := time.Now().Add(-24 * time.Hour)
	for _, p := range []string{cfg.sentLog, own} {
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, yesterday, yesterday)
	}

	housekeeping(&state{})

	for _, p := range []string{cfg.sentLog, own} {
		if _, err := os.Stat(p + "." + utcDay(yesterday)); err != nil {
			t.Errorf("%s was not rotated: %v", filepath.Base(p), err)
		}
	}
}
