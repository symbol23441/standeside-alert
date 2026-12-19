package config

import (
	"os"
	"strings"
	"testing"
)

func getenvOf(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

func TestResolvedDefaults(t *testing.T) {
	r := Settings{}.Resolved(getenvOf(nil))
	if r.AlertsFile != "/var/log/alerts/alerts.ndjson" {
		t.Fatalf("alerts file = %q", r.AlertsFile)
	}
	if r.StateFile != "/var/log/alerts/.alert-dispatch.state" || r.SentLog != "/var/log/alerts/alerts-sent.log" {
		t.Fatalf("derived paths: %q %q", r.StateFile, r.SentLog)
	}
	if r.WebListen != "127.0.0.1:8099" {
		t.Fatalf("web listen = %q", r.WebListen)
	}
	if r.BatchMax != 500 || r.MaxMsgBytes != 4000 || r.RetryMax != 10 || r.RetryQueueMax != 500 {
		t.Fatalf("numbers: %+v", r)
	}
	if r.RetryBackoffSec != 60 || r.RetryBackoffMaxSec != 3600 || r.RotateMaxBytes != 64*1024*1024 || r.RetainDays != 30 {
		t.Fatalf("numbers: %+v", r)
	}
	if !r.Rotate || !r.Compress || r.MinIntervalMs != 0 || r.TZ != "" || r.WebToken != "" {
		t.Fatalf("flags and empties: %+v", r)
	}
	if !r.Web {
		t.Fatal("web defaults to on")
	}
}

// A set field wins over the default, and an environment variable wins over
// both. retry_max 0 means retry forever, and only the value 0 turns the
// on/off fields off.
func TestResolvedOverrides(t *testing.T) {
	zero := 0
	off := false
	s := Settings{BatchMax: intPtr(7), RetryMax: &zero, Rotate: &off, TZ: strPtr("Asia/Shanghai")}
	env := map[string]string{
		"ALERT_BATCH_MAX": "9",
		"ALERT_RETRY_MAX": "0",
		"ALERT_ROTATE":    "0",
		"ALERT_TZ":        "UTC",
	}
	r := s.Resolved(getenvOf(env))
	if r.BatchMax != 9 {
		t.Fatalf("env lost: %d", r.BatchMax)
	}
	if r.RetryMax != 0 {
		t.Fatalf("retry_max 0 lost: %d", r.RetryMax)
	}
	if r.Rotate {
		t.Fatal("ALERT_ROTATE=0 did not disable")
	}
	if r.TZ != "UTC" {
		t.Fatalf("tz = %q", r.TZ)
	}
	// The setting applies where the environment is silent, and the derived
	// paths follow a moved alerts file.
	env = map[string]string{}
	r = s.Resolved(getenvOf(env))
	if r.BatchMax != 7 || r.TZ != "Asia/Shanghai" || r.Rotate {
		t.Fatalf("setting lost: %+v", r)
	}
	if r.RetryMax != 0 {
		t.Fatal("set 0 fell back to the default")
	}
	// An environment value that is not a number is ignored.
	r = Settings{}.Resolved(getenvOf(map[string]string{"ALERT_BATCH_MAX": "many"}))
	if r.BatchMax != 500 {
		t.Fatalf("garbage env value applied: %d", r.BatchMax)
	}
}

// web turns the serve-mode page off; only the value 0 in the environment
// does the same there, and the environment wins over the file.
func TestResolvedWebOnOff(t *testing.T) {
	off := false
	if (Settings{Web: &off}).Resolved(getenvOf(nil)).Web {
		t.Fatal("web: false in settings.json still resolved to on")
	}
	env := map[string]string{"ALERT_WEB": "1"}
	if !(Settings{Web: &off}).Resolved(getenvOf(env)).Web {
		t.Fatal("ALERT_WEB=1 did not win over the file")
	}
	if (Settings{}).Resolved(getenvOf(map[string]string{"ALERT_WEB": "0"})).Web {
		t.Fatal("ALERT_WEB=0 did not turn the web off")
	}
	if !(Settings{}).Resolved(getenvOf(map[string]string{"ALERT_WEB": "anything"})).Web {
		t.Fatal("only 0 turns the web off, as with the other on/off fields")
	}
}

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

func TestSettingsValidation(t *testing.T) {
	negative := -1
	s := Settings{BatchMax: &negative}
	if _, err := checkSettings(s); err == nil || !strings.Contains(err.Error(), "batch_max") {
		t.Fatalf("negative batch_max: %v", err)
	}
	s = Settings{TZ: strPtr("Not/AZone")}
	if _, err := checkSettings(s); err == nil || !strings.Contains(err.Error(), "tz") {
		t.Fatalf("bad tz: %v", err)
	}
	if _, err := checkSettings(Settings{TZ: strPtr("Asia/Shanghai")}); err != nil {
		t.Fatalf("good tz: %v", err)
	}
	if _, err := decodeSettings([]byte(`{"nope": 1}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
}

// An override exists for the run only: whatever the environment says, the
// file keeps what was saved into it.
func TestEnvOverrideNeverWrittenBack(t *testing.T) {
	t.Setenv("ALERT_BATCH_MAX", "9")
	t.Setenv("ALERT_RETRY_MAX", "0")
	dir := t.TempDir()
	s := mustOpen(t, dir)
	next := s.Current().Clone()
	seven := 7
	next.Settings.BatchMax = &seven
	if err := s.Save(next, s.Digest(), "set batch_max"); err != nil {
		t.Fatal(err)
	}
	onDisk := readAsUser(t, dir, settingsName)
	if !strings.Contains(onDisk, `"batch_max": 7`) {
		t.Fatalf("settings.json = %s", onDisk)
	}
	if strings.Contains(onDisk, "9") || strings.Contains(onDisk, "retry_max") {
		t.Fatalf("an override or a default leaked into the file: %s", onDisk)
	}
	if got := (Settings{}).Resolved(func(k string) string { return os.Getenv(k) }).BatchMax; got != 9 {
		t.Fatalf("override not applied: %d", got)
	}
}
