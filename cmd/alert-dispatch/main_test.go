package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMark(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":1}`:   `{"a":1}`,
		` {"a":1} `: ` {"a":1} `,
		`[1,2]`:     `[unparsable] [1,2]`,
		`{"a":`:     `[unparsable] {"a":`,
		`plain`:     `[unparsable] plain`,
	} {
		if got := mark(in); got != want {
			t.Errorf("mark(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncate(t *testing.T) {
	cfg.maxMsgBytes = 100
	if s := strings.Repeat("a", 100); truncate(s) != s {
		t.Fatal("at the limit must not truncate")
	}
	got := truncate(strings.Repeat("告", 50)) // 150 bytes, cut at 60 = 20 whole runes
	if !strings.HasSuffix(got, "...[truncated 150 bytes]") || !utf8.ValidString(got) {
		t.Fatalf("got %q", got)
	}
	got = truncate("a" + strings.Repeat("告", 50)) // cut at 60 splits a rune
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "a"+strings.Repeat("告", 19)+"...") {
		t.Fatalf("got %q", got)
	}
}

func TestJSONStringKeepsHTMLAndUnicode(t *testing.T) {
	if got := jsonString(`<a&b> "告警"`); got != `"<a&b> \"告警\""` {
		t.Fatalf("got %s", got)
	}
}

// An invalid ALERT_TZ fails at startup, before the cursor is read, and does so
// even when ALERT_RULES is unset.
func TestInvalidTimezoneFailsBeforeCursor(t *testing.T) {
	dir := t.TempDir()
	cfg = config{
		alertsFile: filepath.Join(dir, "alerts.ndjson"),
		stateFile:  filepath.Join(dir, ".alert-dispatch.state"),
		sentLog:    filepath.Join(dir, "alerts-sent.log"),
		channel:    "file",
	}
	t.Setenv("ALERT_TZ", "Not/AZone")
	t.Setenv("ALERT_RULES", "")
	if err := os.WriteFile(cfg.stateFile, []byte(`{"inode": 7, "offset": 3, "consecutive_failures": 0}`), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(cfg.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if code := run(); code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if cfg.location != nil {
		t.Fatal("an invalid ALERT_TZ resolved to a location")
	}
	after, err := os.ReadFile(cfg.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("state changed from %s to %s", before, after)
	}
}

// --web's listen address is the flag, then ALERT_WEB_LISTEN, then the default.
// A flag of "" is "not given". The dispatcher and --preview never consult it.
func TestWebListen(t *testing.T) {
	t.Setenv("ALERT_WEB_LISTEN", "192.0.2.1:9")
	if got := webListen("127.0.0.1:1"); got != "127.0.0.1:1" {
		t.Fatalf("flag = %q", got)
	}
	if got := webListen(""); got != "192.0.2.1:9" {
		t.Fatalf("env = %q", got)
	}
	clearEnv(t, "ALERT_WEB_LISTEN")
	if got := webListen(""); got != defaultListen {
		t.Fatalf("default = %q, want %s", got, defaultListen)
	}
}

// ALERT_ENV_FILE fills the variables --web reads, and a value already in the
// process environment wins. A file that cannot be read is a startup error.
// Only the five web variables are applied; everything else in the file is left
// to the process environment.
func TestApplyWebEnvFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alert-dispatch.env")
	body := "" +
		"# comment\n" +
		"ALERT_RULES=/from/file/rules.json\n" +
		"ALERT_TZ=Asia/Shanghai\n" +
		"ALERT_MAX_MSG_BYTES=1234\n" +
		"ALERT_WEB_LISTEN=192.0.2.8:9\n" +
		"ALERT_WEB_TOKEN=from-file\n" +
		"ALERT_CHANNEL=webhook\n" +
		"ALERT_RULES=/from/file/again.json\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)
	t.Setenv("ALERT_RULES", "/from/env/rules.json")
	clearEnv(t, "ALERT_TZ")
	clearEnv(t, "ALERT_MAX_MSG_BYTES")
	clearEnv(t, "ALERT_WEB_LISTEN")
	clearEnv(t, "ALERT_WEB_TOKEN")
	t.Setenv("ALERT_CHANNEL", "file")
	if err := applyWebEnvFile(); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{
		"ALERT_RULES":         os.Getenv("ALERT_RULES"),
		"ALERT_TZ":            os.Getenv("ALERT_TZ"),
		"ALERT_MAX_MSG_BYTES": os.Getenv("ALERT_MAX_MSG_BYTES"),
		"ALERT_WEB_LISTEN":    os.Getenv("ALERT_WEB_LISTEN"),
		"ALERT_WEB_TOKEN":     os.Getenv("ALERT_WEB_TOKEN"),
		"ALERT_CHANNEL":       os.Getenv("ALERT_CHANNEL"),
	}
	want := map[string]string{
		"ALERT_RULES":         "/from/env/rules.json",
		"ALERT_TZ":            "Asia/Shanghai",
		"ALERT_MAX_MSG_BYTES": "1234",
		"ALERT_WEB_LISTEN":    "192.0.2.8:9",
		"ALERT_WEB_TOKEN":     "from-file",
		"ALERT_CHANNEL":       "file",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	t.Setenv("ALERT_ENV_FILE", filepath.Join(dir, "missing.env"))
	if err := applyWebEnvFile(); err == nil || !strings.Contains(err.Error(), "ALERT_ENV_FILE") {
		t.Fatalf("missing file: %v", err)
	}
	if err := os.WriteFile(path, []byte("ALERT_TZ=\"unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)
	if err := applyWebEnvFile(); err == nil || !strings.Contains(err.Error(), "ALERT_ENV_FILE") {
		t.Fatalf("bad file: %v", err)
	}
	clearEnv(t, "ALERT_ENV_FILE")
	clearEnv(t, "ALERT_TZ")
	if err := applyWebEnvFile(); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("ALERT_TZ") != "" {
		t.Fatalf("unset ALERT_ENV_FILE still applied a file")
	}
}

// clearEnv removes key for this test. t.Setenv(key, "") leaves it set, which is
// not the same as absent for a caller that uses LookupEnv.
func clearEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}
