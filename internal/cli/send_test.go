package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runSend runs Send with the given stdin and arguments, writing to buffers.
func runSend(stdin string, args ...string) (code int, stdout, stderr *bytes.Buffer) {
	out, errw := &bytes.Buffer{}, &bytes.Buffer{}
	code = Send(args, Streams{Stdin: strings.NewReader(stdin), Stdout: out, Stderr: errw})
	return code, out, errw
}

func sendFile(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "alerts.ndjson")
}

func sendLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func sendOne(t *testing.T, path string) map[string]any {
	t.Helper()
	ls := sendLines(t, path)
	if len(ls) != 1 {
		t.Fatalf("want 1 line, got %q", ls)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ls[0]), &m); err != nil {
		t.Fatalf("bad line %q: %v", ls[0], err)
	}
	return m
}

func TestSendTextWrapsIntoMessageObject(t *testing.T) {
	t.Setenv("ALERT_SRC", "")
	t.Setenv("ALERT_HOST", "h1")
	f := sendFile(t)
	code, _, stderr := runSend("", "--src", "cron", "--file", f, "disk almost full")
	if code != 0 || stderr.Len() != 0 {
		t.Fatal(code, stderr.String())
	}
	m := sendOne(t, f)
	if m["kind"] != defaultSendKind || m["src"] != "cron" || m["host"] != "h1" || m["message"] != "disk almost full" {
		t.Fatal(m)
	}
	ts, ok := m["ts"].(string)
	if !ok || !strings.HasPrefix(ts, "20") {
		t.Fatal(m)
	}
	if _, ok := m["pid"].(float64); !ok {
		t.Fatal(m)
	}
}

func TestSendJSONObjectKeepsBusinessFields(t *testing.T) {
	f := sendFile(t)
	code, _, stderr := runSend("", "--file", f, `{"kind":"deploy","app":"api","ok":true}`)
	if code != 0 || stderr.Len() != 0 {
		t.Fatal(code, stderr.String())
	}
	if ls := sendLines(t, f); len(ls) != 1 || ls[0] != `{"kind":"deploy","app":"api","ok":true}` {
		t.Fatal(ls)
	}
}

func TestSendMultipleArgsAreOneMessage(t *testing.T) {
	f := sendFile(t)
	code, _, _ := runSend("", "--file", f, "job", "5", "failed")
	if code != 0 {
		t.Fatal(code)
	}
	if m := sendOne(t, f); m["message"] != "job 5 failed" {
		t.Fatal(m)
	}
}

func TestSendStdinLines(t *testing.T) {
	t.Setenv("ALERT_SRC", "from-env")
	f := sendFile(t)
	code, _, stderr := runSend("first line\n\nsecond line\n", "--file", f)
	if code != 0 || stderr.Len() != 0 {
		t.Fatal(code, stderr.String())
	}
	ls := sendLines(t, f)
	if len(ls) != 2 {
		t.Fatal(ls)
	}
	var m map[string]any
	if json.Unmarshal([]byte(ls[0]), &m) != nil || m["message"] != "first line" || m["src"] != "from-env" {
		t.Fatal(ls[0])
	}
	if json.Unmarshal([]byte(ls[1]), &m) != nil || m["message"] != "second line" {
		t.Fatal(ls[1])
	}
}

func TestSendStdinObjects(t *testing.T) {
	f := sendFile(t)
	// One pretty-printed object on stdin is structured input.
	code, _, stderr := runSend("{\n  \"kind\": \"x\",\n  \"n\": 1\n}\n", "--file", f)
	if code != 0 || stderr.Len() != 0 {
		t.Fatal(code, stderr.String())
	}
	if ls := sendLines(t, f); len(ls) != 1 || ls[0] != `{"kind":"x","n":1}` {
		t.Fatal(ls)
	}

	// One JSON object per line keeps every line structured.
	f = sendFile(t)
	code, _, _ = runSend("{\"a\":1}\n{\"b\":2}\n", "--file", f)
	if code != 0 {
		t.Fatal(code)
	}
	if ls := sendLines(t, f); len(ls) != 2 || ls[0] != `{"a":1}` || ls[1] != `{"b":2}` {
		t.Fatal(ls)
	}

	// Mixed input: object lines structured, text lines wrapped.
	f = sendFile(t)
	code, _, stderr = runSend("{\"c\":3}\nplain text\n", "--file", f)
	if code != 0 || stderr.Len() != 0 {
		t.Fatal(code, stderr.String())
	}
	ls := sendLines(t, f)
	if len(ls) != 2 || ls[0] != `{"c":3}` {
		t.Fatal(ls)
	}
	var m map[string]any
	if json.Unmarshal([]byte(ls[1]), &m) != nil || m["message"] != "plain text" {
		t.Fatal(ls[1])
	}
}

func TestSendObjectLookingInvalidInputStaysText(t *testing.T) {
	t.Setenv("ALERT_SRC", "")
	f := sendFile(t)
	code, _, stderr := runSend("", "--file", f, `{"broken`)
	if code != 0 || !strings.Contains(stderr.String(), "sent as text") {
		t.Fatal(code, stderr.String())
	}
	if m := sendOne(t, f); m["message"] != `{"broken` {
		t.Fatal(m)
	}

	code, _, stderr = runSend("{\"x\n", "--file", f)
	if code != 0 || !strings.Contains(stderr.String(), "sent as text") {
		t.Fatal(code, stderr.String())
	}
	ls := sendLines(t, f)
	if len(ls) != 2 {
		t.Fatal(ls)
	}
}

func TestSendEmptyInputWarnsButExitsZero(t *testing.T) {
	f := sendFile(t)
	code, _, stderr := runSend("", "--file", f)
	if code != 0 || !strings.Contains(stderr.String(), "no input") {
		t.Fatal(code, stderr.String())
	}
	if ls := sendLines(t, f); ls != nil {
		t.Fatal(ls)
	}
	if code, _, _ = runSend("", "--file", f, "--strict"); code != 2 {
		t.Fatal(code)
	}
}

func TestSendUnwritableWarnsAndExitsQuickly(t *testing.T) {
	code, _, stderr := runSend("", "--file", "/nonexistent-dir/alerts.ndjson", "k")
	if code != 0 || !strings.Contains(stderr.String(), "not written") {
		t.Fatal(code, stderr.String())
	}
	start := time.Now()
	code, _, _ = runSend("", "--file", "/nonexistent-dir/alerts.ndjson", "--strict", "k")
	if code != 1 || time.Since(start) > 1500*time.Millisecond {
		t.Fatal(code, time.Since(start))
	}
}

func TestSendStrictInvalidInput(t *testing.T) {
	f := sendFile(t)
	if code, _, stderr := runSend("", "--file", f, "--strict", `{"broken`); code != 2 {
		t.Fatal(code, stderr.String())
	}
	if ls := sendLines(t, f); ls != nil {
		t.Fatal(ls)
	}
	if code, _, _ := runSend("", "--file", f, "--strict", "--nope", "k"); code != 2 {
		t.Fatal(code)
	}
	if code, _, _ := runSend("ok\n", "--file", f, "--strict"); code != 0 {
		t.Fatal(code)
	}
}
