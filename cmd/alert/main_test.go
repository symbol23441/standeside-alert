package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

var bin string // the alert binary, built once by TestMain

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "alert-bin")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "alert")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		panic(fmt.Sprintf("build: %v\n%s", err, out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type res struct {
	code           int
	stdout, stderr string
	took           time.Duration
}

// alert runs the binary with ALERTS_FILE=file and returns its exit code and output.
func alert(t *testing.T, file string, args ...string) res {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "ALERTS_FILE="+file, "ALERT_SRC=", "ALERT_HOST=h1")
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	t0 := time.Now()
	err := cmd.Run()
	r := res{stdout: o.String(), stderr: e.String(), took: time.Since(t0)}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		r.code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return r
}

// sendWithStdin runs the binary's send with input as stdin and ALERTS_FILE=file.
func sendWithStdin(t *testing.T, file, input string) res {
	t.Helper()
	cmd := exec.Command(bin, "send")
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = append(os.Environ(), "ALERTS_FILE="+file, "ALERT_SRC=", "ALERT_HOST=h1")
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	t0 := time.Now()
	err := cmd.Run()
	r := res{stdout: o.String(), stderr: e.String(), took: time.Since(t0)}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		r.code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return r
}

func tmpFile(t *testing.T) string {
	return filepath.Join(t.TempDir(), "alerts.ndjson")
}

func readLines(t *testing.T, path string) []string {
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

func readOne(t *testing.T, path string) (string, map[string]any) {
	t.Helper()
	ls := readLines(t, path)
	if len(ls) != 1 {
		t.Fatalf("want 1 line, got %q", ls)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ls[0]), &m); err != nil {
		t.Fatalf("bad line %q: %v", ls[0], err)
	}
	return ls[0], m
}

// ------------------------------------------------------------------ emit

func TestEmitFields(t *testing.T) {
	f := tmpFile(t)
	r := alert(t, f, "emit", "--src", "backup", "disk_full", "path=/data x", "used:=93.5", "ok:=true",
		`obj:={"a": [1, 2]}`, "eq=a=b", "path=/data2")
	if r.code != 0 || r.stderr != "" {
		t.Fatal(r)
	}
	line, _ := readOne(t, f)
	want := fmt.Sprintf(`"src":"backup","kind":"disk_full","host":"h1","pid":%s,"path":"/data2","used":93.5,"ok":true,"obj":{"a":[1,2]},"eq":"a=b"}`,
		line[strings.Index(line, `"pid":`)+6:strings.Index(line, `,"path"`)])
	if !strings.HasPrefix(line, `{"ts":"`) || !strings.HasSuffix(line, want) {
		t.Fatal(line)
	}
}

func TestEmitDefaultSrcAndEnvSrc(t *testing.T) {
	f := tmpFile(t)
	alert(t, f, "emit", "k")
	if _, m := readOne(t, f); m["src"] != "alert" {
		t.Fatal(m)
	}
	f2 := tmpFile(t)
	cmd := exec.Command(bin, "emit", "k")
	cmd.Env = append(os.Environ(), "ALERTS_FILE="+f2, "ALERT_SRC=from-env")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, m := readOne(t, f2); m["src"] != "from-env" {
		t.Fatal(m)
	}
}

func TestEmitJSON(t *testing.T) {
	f := tmpFile(t)
	r := alert(t, f, "emit", "--json", "{\"kind\": \"x\",\n \"n\": 1}")
	if r.code != 0 {
		t.Fatal(r)
	}
	if line, _ := readOne(t, f); line != `{"kind":"x","n":1}` {
		t.Fatal(line)
	}
}

func TestEmitInvalidInputStillExitsZero(t *testing.T) {
	f := tmpFile(t)
	r := alert(t, f, "emit", "k", "bad:={", "noequals", "good=1")
	if r.code != 0 || !strings.Contains(r.stderr, "invalid JSON") || !strings.Contains(r.stderr, "_args") {
		t.Fatal(r)
	}
	if _, m := readOne(t, f); m["bad"] != "{" || fmt.Sprint(m["_args"]) != "[noequals]" || m["good"] != "1" {
		t.Fatal(m)
	}

	f = tmpFile(t)
	for _, js := range []string{"[1]", "{", `{"a":1} {"b":2}`, ""} {
		if r := alert(t, f, "emit", "--json", js); r.code != 0 {
			t.Fatal(js, r)
		}
	}
	for _, l := range readLines(t, f) {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) != nil || m["kind"] != "alert_invalid_json" {
			t.Fatal(l)
		}
	}

	f = tmpFile(t)
	for _, args := range [][]string{{"emit"}, {"emit", "--nope", "k"}, {"emit", "a=1"}} {
		if r := alert(t, f, args...); r.code != 0 || r.stderr == "" {
			t.Fatal(args, r)
		}
	}
}

func TestEmitStrict(t *testing.T) {
	f := tmpFile(t)
	for _, args := range [][]string{
		{"emit", "--strict", "k", "bad:={"},
		{"emit", "--src", "s", "--strict", "--json", "[1]"},
		{"emit", "--strict", "--nope", "k"},
		{"emit", "--strict"},
	} {
		if r := alert(t, f, args...); r.code != 2 {
			t.Fatal(args, r)
		}
	}
	if ls := readLines(t, f); ls != nil {
		t.Fatal(ls)
	}
	if r := alert(t, f, "emit", "--strict", "k", "a:=1"); r.code != 0 {
		t.Fatal(r)
	}
}

func TestEmitUnwritableReturnsQuickly(t *testing.T) {
	r := alert(t, "/nonexistent-dir/alerts.ndjson", "emit", "k", "a=1")
	if r.code != 0 || !strings.Contains(r.stderr, "not written") || r.took > 1500*time.Millisecond {
		t.Fatal(r)
	}
	if r := alert(t, "/nonexistent-dir/alerts.ndjson", "emit", "--strict", "k"); r.code != 1 {
		t.Fatal(r)
	}
}

func TestVersionAndHelp(t *testing.T) {
	if r := alert(t, "", "--version"); r.code != 0 || !strings.HasPrefix(r.stdout, "alert ") {
		t.Fatal(r)
	}
	if r := alert(t, "", "help"); r.code != 0 || !strings.Contains(r.stdout, "alert emit") ||
		!strings.Contains(r.stdout, "alert send") || !strings.Contains(r.stdout, "alert web") {
		t.Fatal(r)
	}
	if r := alert(t, "", "bogus"); r.code != 2 {
		t.Fatal(r)
	}
	if r := alert(t, ""); r.code != 2 {
		t.Fatal(r)
	}
}

// ------------------------------------------------------------------ run

func TestRunSuccessEmitsNothing(t *testing.T) {
	f := tmpFile(t)
	r := alert(t, f, "run", "--", "sh", "-c", "echo out; echo err >&2")
	if r.code != 0 || r.stdout != "out\n" || r.stderr != "err\n" {
		t.Fatal(r)
	}
	if ls := readLines(t, f); ls != nil {
		t.Fatal(ls)
	}
}

func TestRunFailureEmitsTail(t *testing.T) {
	f := tmpFile(t)
	r := alert(t, f, "run", "--kind", "job_failed", "--tail", "5", "--",
		"sh", "-c", "for i in 1 2 3 4 5 6 7 8; do echo line$i; done; sleep 0.2; echo oops >&2; exit 3")
	if r.code != 3 || !strings.Contains(r.stdout, "line1\n") || r.stderr != "oops\n" {
		t.Fatal(r)
	}
	_, m := readOne(t, f)
	if m["kind"] != "job_failed" || m["src"] != "sh" || m["exit_code"] != 3.0 || m["signal"] != nil ||
		m["output"] != "line5\nline6\nline7\nline8\noops" || m["host"] != "h1" {
		t.Fatal(m)
	}
	if m["cmd"] != `sh -c 'for i in 1 2 3 4 5 6 7 8; do echo line$i; done; sleep 0.2; echo oops >&2; exit 3'` {
		t.Fatal(m["cmd"])
	}
	if _, ok := m["duration_ms"].(float64); !ok || m["msg"] != "sh failed with exit code 3" {
		t.Fatal(m)
	}
}

func TestRunExitCodePropagates(t *testing.T) {
	for _, code := range []int{1, 42, 255} {
		if r := alert(t, tmpFile(t), "run", "sh", "-c", fmt.Sprintf("exit %d", code)); r.code != code {
			t.Fatal(code, r)
		}
	}
}

func TestRunKilledBySignal(t *testing.T) {
	f := tmpFile(t)
	r := alert(t, f, "run", "--", "sh", "-c", "kill -TERM $$")
	if r.code != 143 {
		t.Fatal(r)
	}
	if _, m := readOne(t, f); m["signal"] != "SIGTERM" || m["exit_code"] != 143.0 {
		t.Fatal(m)
	}
}

func TestRunForwardsSignals(t *testing.T) {
	f := tmpFile(t)
	cmd := exec.Command(bin, "run", "--", "sleep", "30")
	cmd.Env = append(os.Environ(), "ALERTS_FILE="+f)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // let alert start the child
	t0 := time.Now()
	cmd.Process.Signal(syscall.SIGTERM)
	err := cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 143 || time.Since(t0) > 3*time.Second {
		t.Fatal(err)
	}
	if _, m := readOne(t, f); m["signal"] != "SIGTERM" || m["src"] != "sleep" {
		t.Fatal(m)
	}
}

func TestRunCommandNotFound(t *testing.T) {
	f := tmpFile(t)
	if r := alert(t, f, "run", "--", "/nonexistent/cmd", "x"); r.code != 127 {
		t.Fatal(r)
	}
	if _, m := readOne(t, f); m["exit_code"] != 127.0 || !strings.Contains(fmt.Sprint(m["error"]), "no such file") {
		t.Fatal(m)
	}
	if r := alert(t, tmpFile(t), "run", "no-such-command-xyz"); r.code != 127 {
		t.Fatal(r)
	}
	dir := t.TempDir() // found but not executable
	if r := alert(t, tmpFile(t), "run", dir); r.code != 126 {
		t.Fatal(r)
	}
}

func TestRunBadFlagStillRunsCommand(t *testing.T) {
	r := alert(t, tmpFile(t), "run", "--nope", "--", "sh", "-c", "echo ran; exit 4")
	if r.code != 4 || r.stdout != "ran\n" || !strings.Contains(r.stderr, "using default") {
		t.Fatal(r)
	}
	if r := alert(t, tmpFile(t), "run"); r.code != 2 {
		t.Fatal(r)
	}
}

// A reader that closes early must not kill alert before the failing job is reported.
func TestRunReportsAfterStdoutReaderGoesAway(t *testing.T) {
	f := tmpFile(t)
	cmd := exec.Command(bin, "run", "--", "sh", "-c", "i=0; while [ $i -lt 20000 ]; do echo line$i; i=$((i+1)); done; exit 3")
	cmd.Env = append(os.Environ(), "ALERTS_FILE="+f, "ALERT_SRC=", "ALERT_HOST=h1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Read(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	out.Close() // like `| head -1`
	err = cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() == 141 || ee.ExitCode() == -1 {
		t.Fatalf("alert was killed: %v", err)
	}
	if _, m := readOne(t, f); m["kind"] != "command_failed" {
		t.Fatal(m)
	}
}

func TestRunUnwritableDoesNotDelay(t *testing.T) {
	r := alert(t, "/nonexistent-dir/alerts.ndjson", "run", "sh", "-c", "exit 5")
	if r.code != 5 || r.took > 1500*time.Millisecond {
		t.Fatal(r)
	}
}

// ------------------------------------------------------------------ send

func TestSendTextJSONAndPipeProduceLegalRecords(t *testing.T) {
	f := tmpFile(t)
	r := alert(t, f, "send", "--src", "cron", "disk almost full on /data")
	if r.code != 0 || r.stderr != "" {
		t.Fatal(r)
	}
	_, m := readOne(t, f)
	if m["kind"] != "message" || m["src"] != "cron" || m["host"] != "h1" ||
		m["message"] != "disk almost full on /data" || !strings.HasPrefix(fmt.Sprint(m["ts"]), "20") {
		t.Fatal(m)
	}

	// A single JSON object keeps its business fields as they are.
	f = tmpFile(t)
	if r := alert(t, f, "send", `{"kind":"deploy","app":"api","ok":true}`); r.code != 0 || r.stderr != "" {
		t.Fatal(r)
	}
	if line, _ := readOne(t, f); line != `{"kind":"deploy","app":"api","ok":true}` {
		t.Fatal(line)
	}

	// With no arguments, stdin is read: one alert per non-empty line.
	f = tmpFile(t)
	cmd := exec.Command(bin, "send")
	cmd.Stdin = strings.NewReader("first line\n\nsecond line\n")
	cmd.Env = append(os.Environ(), "ALERTS_FILE="+f, "ALERT_SRC=", "ALERT_HOST=h1")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	ls := readLines(t, f)
	if len(ls) != 2 {
		t.Fatal(ls)
	}
	for i, want := range []string{"first line", "second line"} {
		var m map[string]any
		if json.Unmarshal([]byte(ls[i]), &m) != nil || m["message"] != want {
			t.Fatal(ls[i])
		}
	}

	// stdin with one JSON object per line keeps each line structured.
	f = tmpFile(t)
	cmd = exec.Command(bin, "send")
	cmd.Stdin = strings.NewReader("{\"a\":1}\n{\"b\":2}\n")
	cmd.Env = append(os.Environ(), "ALERTS_FILE="+f)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if ls := readLines(t, f); len(ls) != 2 || ls[0] != `{"a":1}` || ls[1] != `{"b":2}` {
		t.Fatal(ls)
	}

	// Several text arguments are one message.
	f = tmpFile(t)
	if r := alert(t, f, "send", "job", "5", "failed"); r.code != 0 {
		t.Fatal(r)
	}
	if _, m := readOne(t, f); m["message"] != "job 5 failed" {
		t.Fatal(m)
	}
}

func TestSendNeverBreaksTheCaller(t *testing.T) {
	f := tmpFile(t)
	// An argument that looks like an object but is not one is sent as text.
	if r := alert(t, f, "send", `{"broken`); r.code != 0 || !strings.Contains(r.stderr, "sent as text") {
		t.Fatal(r)
	}
	if _, m := readOne(t, f); m["message"] != `{"broken` {
		t.Fatal(m)
	}
	// Empty input sends nothing but still exits 0.
	f = tmpFile(t)
	r := sendWithStdin(t, f, "\n \n")
	if r.code != 0 || !strings.Contains(r.stderr, "no input") {
		t.Fatal(r)
	}
	if ls := readLines(t, f); ls != nil {
		t.Fatal(ls)
	}
	// An unwritable file warns and exits 0 quickly; --strict makes it exit 1.
	r = alert(t, "/nonexistent-dir/alerts.ndjson", "send", "k")
	if r.code != 0 || !strings.Contains(r.stderr, "not written") || r.took > 1500*time.Millisecond {
		t.Fatal(r)
	}
	if r := alert(t, "/nonexistent-dir/alerts.ndjson", "send", "--strict", "k"); r.code != 1 {
		t.Fatal(r)
	}
	// --strict reports invalid input with exit 2 and writes nothing.
	f = tmpFile(t)
	if r := alert(t, f, "send", "--strict", `{"broken`); r.code != 2 {
		t.Fatal(r)
	}
	if ls := readLines(t, f); ls != nil {
		t.Fatal(ls)
	}
}

// ------------------------------------------------------------------ web

func TestWebBadArgs(t *testing.T) {
	for _, args := range [][]string{
		{"web", "a", "b"},
		{"web", "--port", "abc"},
		{"web", "--port", "70000"},
		{"web", "user@host", "--port", "0"},
	} {
		if r := alert(t, tmpFile(t), args...); r.code != 2 || r.stdout != "" {
			t.Fatal(args, r)
		}
	}
	if r := alert(t, tmpFile(t), "web", "--help"); r.code != 0 || !strings.Contains(r.stdout, "alert web") {
		t.Fatal(r)
	}
}

// The local web listens on 127.0.0.1, serves until it is signalled, and exits 0.
func TestWebLocalBinary(t *testing.T) {
	cmd := exec.Command(bin, "web", "--port", "0")
	cmd.Env = append(os.Environ(), "ALERTS_FILE=")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var e bytes.Buffer
	cmd.Stderr = &e
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	url := ""
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if u := serveURL.FindString(sc.Text()); u != "" {
			url = u
			break
		}
	}
	if url == "" {
		t.Fatalf("no web address on stdout: %v", sc.Err())
	}
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "alert web") {
		t.Fatal(resp.StatusCode, string(body))
	}
	t0 := time.Now()
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err, e.String())
	}
	if time.Since(t0) > 3*time.Second {
		t.Fatal("web took too long to stop")
	}
	if _, err := http.Get(url); err == nil {
		t.Fatal("web still serving after SIGTERM")
	}
}

var serveURL = regexp.MustCompile(`http://127\.0\.0\.1:\d+`)
