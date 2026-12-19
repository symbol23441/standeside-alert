package cli

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The remote-mode tests never touch a real ssh: the WebExtras.SSHBinary points
// at this test binary, which re-executes itself as a fake ssh process when
// CLI_FAKE_SSH_HELPER is set (TestMain below). The fake records its arguments
// and lifecycle events in CLI_FAKE_SSH_STATE, binds the forwarded local port
// like a real ssh would, and exits on a signal.
const (
	fakeSSHEnv   = "CLI_FAKE_SSH_HELPER"
	fakeStateEnv = "CLI_FAKE_SSH_STATE"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeSSHEnv); mode != "" {
		runFakeSSH(mode)
	}
	os.Exit(m.Run())
}

// runFakeSSH impersonates ssh for the tunnel tests. mode chooses the behaviour.
func runFakeSSH(mode string) {
	state := os.Getenv(fakeStateEnv)
	appendState := func(event string) {
		if state == "" {
			return
		}
		f, err := os.OpenFile(state, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		fmt.Fprintf(f, "%s\n", event)
		f.Close()
	}
	appendState("args " + strings.Join(os.Args[1:], " "))

	switch mode {
	case "fail":
		fmt.Fprintln(os.Stderr, "ssh: connect to host 203.0.113.9 port 22: connection refused (fake)")
		os.Exit(255)
	case "exit0":
		os.Exit(0)
	}

	port := 0
	for i, arg := range os.Args {
		if arg == "-L" && i+1 < len(os.Args) {
			// spec: 127.0.0.1:<local port>:127.0.0.1:<remote port>
			if parts := strings.Split(os.Args[i+1], ":"); len(parts) == 4 {
				port, _ = strconv.Atoi(parts[1])
			}
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		appendState("bind-fail")
		os.Exit(255)
	}
	appendState("listening")
	defer ln.Close()

	if mode == "listen-die" {
		time.Sleep(300 * time.Millisecond)
		appendState("self-exit")
		os.Exit(0)
	}

	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	appendState("terminated")
	os.Exit(0)
}

// ------------------------------------------------------------------ helpers

// recorder collects what a command wrote, safe for concurrent readers because
// Web runs in a goroutine while the test inspects it.
type recorder struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *recorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *recorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// urlLog records the URLs the browser was asked to open, same locking.
type urlLog struct {
	mu  sync.Mutex
	url []string
}

func (l *urlLog) open(u string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.url = append(l.url, u)
	return nil
}

func (l *urlLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.url...)
}

// startWeb runs Web in the background with a fake ssh and injectable stop
// signals, and returns the handles a test needs.
func startWeb(t *testing.T, mode string, args []string, tweak func(*WebExtras)) (
	sigC chan os.Signal, done <-chan int, stdout, stderr *recorder, browser *urlLog, statePath string,
) {
	t.Helper()
	t.Setenv(fakeSSHEnv, mode)
	statePath = filepath.Join(t.TempDir(), "fake-ssh-state")
	t.Setenv(fakeStateEnv, statePath)

	sigC = make(chan os.Signal, 4)
	stdout, stderr = &recorder{}, &recorder{}
	browser = &urlLog{}
	x := WebExtras{
		Signals:     sigC,
		OpenBrowser: browser.open,
		SSHBinary:   os.Args[0], // this test binary, re-executed as the fake ssh
	}
	if tweak != nil {
		tweak(&x)
	}
	d := make(chan int, 1)
	go func() { d <- Web(args, Streams{Stdout: stdout, Stderr: stderr}, x) }()
	return sigC, d, stdout, stderr, browser, statePath
}

func waitDone(t *testing.T, done <-chan int) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(5 * time.Second):
		t.Fatal("web did not exit")
		return -1
	}
}

func waitFor(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never happened", what)
}

func readState(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Split(string(b), "\n")
}

func stateHas(t *testing.T, path, event string) bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return slices.Contains(strings.Split(string(b), "\n"), event)
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// webGet fetches the URL, retrying briefly while the server starts.
func webGet(url string) (string, error) {
	var last error
	for i := 0; i < 30; i++ {
		resp, err := http.Get(url)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return string(b), nil
		}
		last = err
		time.Sleep(30 * time.Millisecond)
	}
	return "", last
}

var servingURL = regexp.MustCompile(`http://127\.0\.0\.1:(\d+)`)

// ------------------------------------------------------------------ remote mode

func TestTunnelForwardsOverSSHAndOpensBrowser(t *testing.T) {
	port := freePort(t)
	sigC, done, stdout, stderr, browser, state := startWeb(t, "listen",
		[]string{"ubuntu@example.org", "--port", strconv.Itoa(port), "--remote-port", "8099", "--ssh-port", "2222"}, nil)

	want := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitFor(t, "browser", func() bool { return len(browser.all()) > 0 })
	if got := browser.all()[0]; got != want {
		t.Fatalf("browser at %q, want %q (stdout %q stderr %q)", got, want, stdout.String(), stderr.String())
	}
	if n := len(browser.all()); n != 1 {
		t.Fatalf("browser opened %d times", n)
	}
	// The fake ssh binds the forwarded port like a real one.
	if conn, err := net.DialTimeout("tcp", want[len("http://"):], time.Second); err != nil {
		t.Fatalf("tunnel port not listening: %v", err)
	} else {
		conn.Close()
	}

	// ssh must run with the forwarding flags only; -p only when --ssh-port is given.
	events := readState(t, state)
	if len(events) == 0 || !strings.HasPrefix(events[0], "args ") {
		t.Fatalf("fake ssh state %q", events)
	}
	argv := strings.Fields(strings.TrimPrefix(events[0], "args "))
	wantArgv := []string{"-p", "2222", "-N", "-T", "-o", "ExitOnForwardFailure=yes",
		"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:8099", port), "ubuntu@example.org"}
	if fmt.Sprint(argv) != fmt.Sprint(wantArgv) {
		t.Fatalf("ssh argv %q, want %q", argv, wantArgv)
	}

	sigC <- syscall.SIGTERM
	if code := waitDone(t, done); code != 0 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
	if !stateHas(t, state, "terminated") {
		t.Fatal("the ssh process was not terminated on exit")
	}
	if len(browser.all()) != 1 {
		t.Fatalf("browser opened %d times", len(browser.all()))
	}
}

func TestTunnelUsesSSHConfigPortByDefault(t *testing.T) {
	port := freePort(t)
	sigC, done, _, stderr, browser, state := startWeb(t, "listen",
		[]string{"--port", strconv.Itoa(port), "user@example.org"}, nil)
	waitFor(t, "browser", func() bool { return len(browser.all()) > 0 })
	events := readState(t, state)
	if len(events) == 0 || !strings.HasPrefix(events[0], "args ") {
		t.Fatalf("fake ssh state %q", events)
	}
	for _, a := range strings.Fields(strings.TrimPrefix(events[0], "args ")) {
		if a == "-p" {
			t.Fatalf("ssh got an explicit port: %q", events[0])
		}
	}
	sigC <- syscall.SIGINT
	if code := waitDone(t, done); code != 0 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
}

func TestTunnelSSHFailureBeforeReady(t *testing.T) {
	port := freePort(t)
	_, done, _, stderr, browser, _ := startWeb(t, "fail",
		[]string{"--port", strconv.Itoa(port), "ubuntu@example.org"}, nil)
	if code := waitDone(t, done); code != 1 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "exited before the tunnel was ready") ||
		!strings.Contains(stderr.String(), "255") {
		t.Fatalf("stderr %q", stderr.String())
	}
	if len(browser.all()) != 0 {
		t.Fatal("the browser was opened although the tunnel never came up")
	}
}

func TestTunnelSSHExitBeforeReady(t *testing.T) {
	port := freePort(t)
	_, done, _, stderr, browser, _ := startWeb(t, "exit0",
		[]string{"--port", strconv.Itoa(port), "ubuntu@example.org"}, nil)
	if code := waitDone(t, done); code != 1 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
	if len(browser.all()) != 0 {
		t.Fatal("the browser was opened although the tunnel never came up")
	}
}

// When ssh goes away on its own after the tunnel was ready, web closes up cleanly.
func TestTunnelEndsWhenSSHDiesAfterReady(t *testing.T) {
	port := freePort(t)
	_, done, _, stderr, browser, state := startWeb(t, "listen-die",
		[]string{"--port", strconv.Itoa(port), "ubuntu@example.org"}, nil)
	waitFor(t, "browser", func() bool { return len(browser.all()) > 0 })
	if code := waitDone(t, done); code != 0 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
	if len(browser.all()) != 1 {
		t.Fatalf("browser opened %d times", len(browser.all()))
	}
	if !stateHas(t, state, "self-exit") {
		t.Fatal("the fake ssh never exited on its own")
	}
}

// A taken local port is reported with the --port hint, without starting ssh
// and without opening the browser onto the existing service.
func TestTunnelRefusesBusyLocalPort(t *testing.T) {
	occupied := freePort(t)
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(occupied))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	_, done, _, stderr, browser, state := startWeb(t, "listen",
		[]string{"--port", strconv.Itoa(occupied), "ubuntu@example.org"}, nil)
	if code := waitDone(t, done); code != 1 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--port") {
		t.Fatalf("stderr %q", stderr.String())
	}
	if len(browser.all()) != 0 {
		t.Fatal("the browser was opened although the port was taken")
	}
	for _, e := range readState(t, state) {
		if strings.HasPrefix(e, "args") {
			t.Fatal("ssh was started although the local port was taken")
		}
	}
}

// ------------------------------------------------------------------ local mode

func TestLocalServe(t *testing.T) {
	sigC, done, stdout, stderr, browser, _ := startWeb(t, "exit0", []string{"--port", "0"}, func(x *WebExtras) {
		x.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "local-ok")
		})
	})
	waitFor(t, "serving line", func() bool { return servingURL.MatchString(stdout.String()) })
	m := servingURL.FindStringSubmatch(stdout.String())
	url := "http://127.0.0.1:" + m[1]
	if body, err := webGet(url); err != nil || body != "local-ok" {
		t.Fatalf("GET %s: %q, %v (stderr %q)", url, body, err, stderr.String())
	}
	sigC <- syscall.SIGTERM
	if code := waitDone(t, done); code != 0 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
	if got := browser.all(); len(got) != 1 || got[0] != url {
		t.Fatalf("browser %q", got)
	}
	if _, err := webGet(url); err == nil {
		t.Fatal("web still serving after SIGTERM")
	}
}

func TestLocalPlaceholder(t *testing.T) {
	sigC, done, stdout, _, _, _ := startWeb(t, "exit0", []string{"--port", "0"}, nil)
	waitFor(t, "serving line", func() bool { return servingURL.MatchString(stdout.String()) })
	url := servingURL.FindString(stdout.String())
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" ||
		!strings.Contains(string(b), "alert web") {
		t.Fatalf("status %d type %q body %q", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
	sigC <- syscall.SIGINT
	if code := waitDone(t, done); code != 0 {
		t.Fatal(code)
	}
}

func TestLocalRefusesBusyPort(t *testing.T) {
	occupied := freePort(t)
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(occupied))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, done, _, stderr, browser, _ := startWeb(t, "exit0", []string{"--port", strconv.Itoa(occupied)}, nil)
	if code := waitDone(t, done); code != 1 {
		t.Fatalf("web exit %d, stderr %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--port") {
		t.Fatalf("stderr %q", stderr.String())
	}
	if len(browser.all()) != 0 {
		t.Fatal("the browser was opened although the port was taken")
	}
}

// ------------------------------------------------------------------ argument handling

func TestWebBadArgs(t *testing.T) {
	s := Streams{Stdout: io.Discard, Stderr: io.Discard}
	for _, args := range [][]string{
		{"a", "b"},
		{"--", "-invalid"},
		{"user@host", "--remote-port", "0"},
		{"--port", "abc"},
		{"--port", "70000"},
		{"--remote-port", "-1"},
		{"--ssh-port", "99999"},
		{"user@host", "--port", "0"},
		{"user@host", "extra"},
	} {
		if code := Web(args, s, WebExtras{}); code != 2 {
			t.Fatalf("web %q exit %d, want 2", args, code)
		}
	}
	out := &bytes.Buffer{}
	if code := Web([]string{"--help"}, Streams{Stdout: out, Stderr: io.Discard}, WebExtras{}); code != 0 ||
		!strings.Contains(out.String(), "alert web") {
		t.Fatalf("web --help exit %d", code)
	}
}
