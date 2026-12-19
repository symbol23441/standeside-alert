package main

// Tests for `alert web`, the standalone configuration mode. The local web is
// the real store-backed handler on the loopback, and the remote surface
// passes through to internal/cli with its own rules.

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"standeside-alert/internal/cli"
	conf "standeside-alert/internal/config"
)

// webTarget unit tests: the --config-dir extraction and the target pick.
func TestWebTargetParsing(t *testing.T) {
	dir, target, rest := webTarget([]string{"--config-dir", "/x", "--port", "0"})
	if dir != "/x" || target != "" || strings.Join(rest, " ") != "--port 0" {
		t.Fatalf("flag pair: %q %q %q", dir, target, rest)
	}
	dir, target, _ = webTarget([]string{"--config-dir=/x"})
	if dir != "/x" || target != "" {
		t.Fatalf("flag equals: %q %q", dir, target)
	}
	dir, target, _ = webTarget([]string{"-config-dir", "/x"})
	if dir != "/x" {
		t.Fatalf("single dash: %q", dir)
	}
	dir, target, _ = webTarget([]string{"user@host", "--port", "8099"})
	if target != "user@host" || dir != "" {
		t.Fatalf("target: %q %q", dir, target)
	}
	_, target, _ = webTarget(nil)
	if target != "" {
		t.Fatalf("empty args: %q", target)
	}
}

// Local web: the real page and the real API on the loopback, stopped by the
// signal.
func TestWebLocalServesStorePage(t *testing.T) {
	dir := t.TempDir()
	if _, err := conf.Open(conf.Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	sigs := make(chan os.Signal, 2)
	old := webSignals
	webSignals = sigs
	t.Cleanup(func() { webSignals = old })

	var out bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- entryWeb([]string{"--config-dir", dir, "--port", strconv.Itoa(port)},
			cli.Streams{Stdout: &out, Stderr: io.Discard})
	}()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	waitForEntry(t, "the web to listen", 5*time.Second, func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return false
		}
		c.Close()
		return true
	})

	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), "<html") {
		t.Fatalf("page: %d %q", resp.StatusCode, string(page[:min(len(page), 200)]))
	}

	resp, err = http.Get("http://" + addr + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		ConfigDir string `json:"config_dir"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if info.ConfigDir != dir {
		t.Fatalf("info config_dir = %q, want %q", info.ConfigDir, dir)
	}

	sigs <- syscall.SIGINT
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("code = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the signal did not stop the standalone web")
	}
	waitForEntry(t, "the web to close", 5*time.Second, func() bool {
		_, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		return err != nil
	})
}

// A configuration set that does not validate stops the standalone web before
// it listens, naming the file.
func TestWebLocalBadConfigStops(t *testing.T) {
	dir := t.TempDir()
	if _, err := conf.Open(conf.Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "channels.json"), []byte(`nope`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := entryWeb([]string{"--config-dir", dir}, cli.Streams{Stdout: &out, Stderr: &errb})
	if code != 1 || !strings.Contains(errb.String(), "channels.json") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
}

// A remote target edits the remote configuration: --config-dir (a local
// path) is refused, and the remote port rules of cli.Web apply.
func TestWebRemoteArguments(t *testing.T) {
	var errb bytes.Buffer
	code := entryWeb([]string{"user@example.org", "--config-dir", "/tmp/x"},
		cli.Streams{Stdout: io.Discard, Stderr: &errb})
	if code != 2 || !strings.Contains(errb.String(), "remote target") {
		t.Fatalf("config-dir with target: code %d stderr %q", code, errb.String())
	}
	// cli.Web's own rule: remote forwarding needs a fixed --port.
	code = entryWeb([]string{"user@example.org", "--port", "0"},
		cli.Streams{Stdout: io.Discard, Stderr: &errb})
	if code != 2 || !strings.Contains(errb.String(), "fixed --port") {
		t.Fatalf("remote port 0: code %d stderr %q", code, errb.String())
	}
}

// The unified dispatch reaches the standalone web with the flags after the
// subcommand.
func TestEntryWebDispatch(t *testing.T) {
	var errb bytes.Buffer
	code := entryMain([]string{"alert", "web", "user@example.org", "--port", "0"},
		cli.Streams{Stdout: io.Discard, Stderr: &errb})
	if code != 2 || !strings.Contains(errb.String(), "fixed --port") {
		t.Fatalf("dispatch: code %d stderr %q", code, errb.String())
	}
}

// freePort is a port the kernel gave out once; the test binds it again
// quickly, the way the kernel itself hands ports out.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}
