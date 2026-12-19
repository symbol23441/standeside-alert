package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"standeside-alert/internal/cli"
)

// runEntry runs the unified entry under the published name and returns the
// exit code and the two streams.
func runEntry(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := entryMain(append([]string{"alert"}, args...), cli.Streams{Stdout: &out, Stderr: &errb})
	return code, out.String(), errb.String()
}

func TestEntryVersionAndHelp(t *testing.T) {
	for _, v := range [][]string{{"--version"}, {"-version"}, {"version"}} {
		code, out, errb := runEntry(v...)
		if code != 0 || errb != "" || !strings.HasPrefix(out, "alert ") {
			t.Fatalf("%v: code %d out %q err %q", v, code, out, errb)
		}
	}
	code, out, _ := runEntry("help")
	if code != 0 || !strings.Contains(out, "alert serve") || !strings.Contains(out, "alert web") ||
		!strings.Contains(out, "install") || !strings.Contains(out, "alert send") {
		t.Fatalf("help: code %d out %q", code, out)
	}
	if code, out, errb := runEntry("bogus"); code != 2 || !strings.Contains(errb, "unknown command") || out != "" {
		t.Fatalf("unknown command: code %d out %q err %q", code, out, errb)
	}
	// A misspelled flag goes to the bare foreground's flag parser, which
	// reports it as a usage error instead of starting anything.
	if code, _, errb := runEntry("--config-di", "x"); code != 2 || !strings.Contains(errb, "flag provided") {
		t.Fatalf("misspelled flag: code %d err %q", code, errb)
	}
}

// The write commands go through internal/cli, unchanged: same flags, same
// exit codes, same records.
func TestEntryWriteCommands(t *testing.T) {
	f := filepath.Join(t.TempDir(), "alerts.ndjson")
	t.Setenv("ALERTS_FILE", f)
	t.Setenv("ALERT_SRC", "")
	t.Setenv("ALERT_HOST", "h1")

	code, out, errb := runEntry("send", "disk almost full")
	if code != 0 || out != "" || errb != "" {
		t.Fatalf("send: code %d out %q err %q", code, out, errb)
	}
	line, m := readEntryLine(t, f)
	if m["message"] != "disk almost full" || m["kind"] != "message" || m["host"] != "h1" {
		t.Fatalf("send record %s", line)
	}

	f2 := filepath.Join(t.TempDir(), "alerts.ndjson")
	t.Setenv("ALERTS_FILE", f2)
	if code, _, errb := runEntry("emit", "disk_full", "used:=93.5"); code != 0 || errb != "" {
		t.Fatalf("emit: code %d err %q", code, errb)
	}
	_, m = readEntryLine(t, f2)
	if m["kind"] != "disk_full" || m["used"] != 93.5 {
		t.Fatalf("emit record %+v", m)
	}

	if code, _, _ := runEntry("run", "sh", "-c", "exit 4"); code != 4 {
		t.Fatalf("run passthrough: code %d", code)
	}
	if code, _, _ := runEntry("run", "sh", "-c", "echo ok"); code != 0 {
		t.Fatalf("run success: code %d", code)
	}
}

// The dispatcher name keeps its own surface: --version under its own name.
func TestEntryLegacyNameKept(t *testing.T) {
	if !legacyName("/usr/local/bin/alert-dispatch") || !legacyName("alert-dispatch") || !legacyName("alert-dispatch.exe") {
		t.Fatal("the dispatcher name is not recognized")
	}
	if legacyName("alert") || legacyName("/x/dir/alert") || legacyName("alert-test") {
		t.Fatal("another name took the legacy surface")
	}
	var out bytes.Buffer
	// legacyMain reports its version through the real stdout (fmt.Println),
	// so the assertion is on the exit code.
	code := entryMain([]string{"alert-dispatch", "--version"}, cli.Streams{Stdout: &out})
	if code != 0 {
		t.Fatalf("legacy version: code %d out %q", code, out.String())
	}
}

// The internal helper commands stay reachable under the unified name.
func TestEntryInternalHelpers(t *testing.T) {
	t.Setenv("ALERT_RULES", "")
	t.Setenv("ALERT_TZ", "")
	code, out, errb := runEntry("--preview", `{"kind":"lag"}`)
	if code != 0 || errb != "" || !strings.HasPrefix(out, "rule: none") {
		t.Fatalf("--preview: code %d out %q err %q", code, out, errb)
	}
	// The --web helper without ALERT_RULES is the dispatcher's startup error.
	t.Setenv("ALERT_ENV_FILE", "")
	clearEnv(t, "ALERT_WEB_LISTEN")
	var stderr bytes.Buffer
	code = withStderr(&stderr, func() int {
		return entryMain([]string{"alert", "--web"}, cli.Streams{Stdout: io.Discard, Stderr: &stderr})
	})
	if code != 1 || !strings.Contains(stderr.String(), "ALERT_RULES") {
		t.Fatalf("--web: code %d err %q", code, stderr.String())
	}
}

// readEntryLine reads the one line of a one-alert file.
func readEntryLine(t *testing.T, path string) (string, map[string]any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one line, got %q", lines)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("bad line %q: %v", lines[0], err)
	}
	return lines[0], m
}
