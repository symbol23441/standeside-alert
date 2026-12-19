package main

// Tests for the foreground modes (`alert` bare and `alert serve`). The
// resident module is developed separately, so every test runs against an
// injected fake factory and fake resident — the seam must be wired before
// anything starts, and a missing factory must fail loudly instead of
// pretending the sender is running.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"standeside-alert/internal/cli"
	conf "standeside-alert/internal/config"
)

// syncBuffer is an io.Writer safe to read while the foreground writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeResident records what the entry handed it and runs until the stop
// signal, or stops at once with runErr when the test set one.
type fakeResident struct {
	entered chan struct{}
	once    sync.Once
	runErr  error
}

func (f *fakeResident) Run(ctx context.Context) error {
	f.once.Do(func() { close(f.entered) })
	if f.runErr != nil {
		return f.runErr
	}
	<-ctx.Done()
	return nil
}

// fakeFactory is the injected newResident. It records the store and the
// alerts file the entry resolved, and can fail on purpose. built closes
// once the factory ran, which is the sync point for reading res.
type fakeFactory struct {
	res       *fakeResident
	built     chan struct{}
	gotStore  *conf.Store
	gotAlerts string
	buildErr  error
	runErr    error
}

func installFactory(t *testing.T, f *fakeFactory) {
	t.Helper()
	if f.built == nil {
		f.built = make(chan struct{})
	}
	old := newResident
	newResident = func(store *conf.Store, alertsFile string) (resident, error) {
		f.gotStore, f.gotAlerts = store, alertsFile
		if f.buildErr != nil {
			close(f.built)
			return nil, f.buildErr
		}
		if f.res == nil {
			f.res = &fakeResident{entered: make(chan struct{}), runErr: f.runErr}
		}
		close(f.built)
		return f.res, nil
	}
	t.Cleanup(func() { newResident = old })
}

// signalWaiter replaces the foreground's signal source with a channel the
// test sends to, and returns it.
func signalWaiter(t *testing.T) chan<- os.Signal {
	t.Helper()
	old := stopSignals
	sigs := make(chan os.Signal, 2)
	stopSignals = func(injected <-chan os.Signal) (<-chan os.Signal, func()) {
		if injected != nil {
			return injected, func() {}
		}
		return sigs, func() {}
	}
	t.Cleanup(func() { stopSignals = old })
	return sigs
}

// waitFor runs cond until it holds or the timeout passes.
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// waitForResident waits until the factory built the resident and it entered
// Run — the sync point before the test reads anything the factory recorded.
func waitForResident(t *testing.T, f *fakeFactory) {
	t.Helper()
	select {
	case <-f.built:
	case <-time.After(5 * time.Second):
		t.Fatal("the factory was never called")
	}
	select {
	case <-f.res.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the resident never started")
	}
}

// writeSettings plants a settings.json in a fresh configuration directory
// (conf.Open keeps what is there).
func writeSettings(t *testing.T, dir, settings string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
}

// runForegroundAsync starts a foreground run and returns its exit-code
// channel.
func runForegroundAsync(o foregroundOptions) <-chan int {
	done := make(chan int, 1)
	go func() { done <- runForeground(o) }()
	return done
}

// serveSettings is the settings.json every foreground test pins: an alerts
// file in the temporary directory (never /var/log) and a kernel-assigned web
// port.
func serveSettings(alerts string) string {
	return fmt.Sprintf(`{"alerts_file": %q, "web_listen": "127.0.0.1:0"}`, alerts)
}

// The seam must be wired before serve starts anything. A build without the
// resident refuses loudly, touches no file, and starts no web.
func TestForegroundWithoutFactoryRefuses(t *testing.T) {
	if newResident != nil {
		t.Fatalf("newResident is already wired in this build: %T", newResident)
	}
	dir := t.TempDir()
	alerts := filepath.Join(t.TempDir(), "alerts.ndjson")
	writeSettings(t, dir, serveSettings(alerts))
	var out, errb bytes.Buffer
	code := runForeground(foregroundOptions{
		mode: modeServe, dir: dir,
		streams: cli.Streams{Stdout: &out, Stderr: &errb},
	})
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "newResident is nil") || !strings.Contains(errb.String(), "refusing") {
		t.Fatalf("stderr %q", errb.String())
	}
	if _, err := os.Stat(alerts); !os.IsNotExist(err) {
		t.Fatal("the alerts file was created although nothing is wired")
	}
	if strings.Contains(out.String(), "web: serving") {
		t.Fatal("the web started although nothing is wired")
	}
}

// A factory that cannot build the resident is a loud start failure, too.
func TestForegroundFactoryError(t *testing.T) {
	installFactory(t, &fakeFactory{buildErr: fmt.Errorf("state file unreadable")})
	dir := t.TempDir()
	t.Setenv("ALERTS_FILE", "") // the serve default would be injected; keep the env clean
	var out, errb bytes.Buffer
	code := runForeground(foregroundOptions{
		mode: modeServe, dir: dir,
		streams: cli.Streams{Stdout: &out, Stderr: &errb},
	})
	if code != 1 || !strings.Contains(errb.String(), "state file unreadable") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
}

// A resident that stops with an error stops the foreground with exit 1.
func TestForegroundResidentError(t *testing.T) {
	f := &fakeFactory{runErr: fmt.Errorf("scan failed")}
	installFactory(t, f)
	signalWaiter(t)
	dir := t.TempDir()
	alerts := filepath.Join(t.TempDir(), "alerts.ndjson")
	writeSettings(t, dir, serveSettings(alerts))
	t.Setenv("ALERTS_FILE", "")
	done := runForegroundAsync(foregroundOptions{
		mode: modeServe, dir: dir,
		streams: cli.Streams{Stdout: io.Discard, Stderr: io.Discard},
	})
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("code = %d, want 1", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a failing resident did not stop the foreground")
	}
}

// Serve runs the resident with the resolved store and alerts file, serves
// the store-backed web, and stops cleanly on the signal.
func TestForegroundServeRunsResidentAndWeb(t *testing.T) {
	f := &fakeFactory{}
	installFactory(t, f)
	sigs := signalWaiter(t)
	dir := t.TempDir()
	alerts := filepath.Join(t.TempDir(), "alerts.ndjson")
	writeSettings(t, dir, serveSettings(alerts))
	var out, errb syncBuffer
	done := runForegroundAsync(foregroundOptions{
		mode: modeServe, dir: dir,
		streams: cli.Streams{Stdout: &out, Stderr: &errb},
	})

	select {
	case <-f.built:
	case <-time.After(5 * time.Second):
		t.Fatal("the factory was never called")
	}
	waitForResident(t, f)
	waitFor(t, "the web banner", 5*time.Second, func() bool {
		return strings.Contains(out.String(), "web: serving http://127.0.0.1:")
	})
	url := strings.TrimSpace(strings.TrimPrefix(
		strings.Split(out.String(), "web: serving ")[1], ""))
	url = strings.Fields(url)[0]

	resp, err := http.Get(url + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		ConfigDir string `json:"config_dir"`
		Version   string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if info.ConfigDir != dir || info.Version != version {
		t.Fatalf("info: %+v", info)
	}
	if f.gotAlerts != alerts || f.gotStore.Dir() != dir {
		t.Fatalf("factory got alerts %q store %q", f.gotAlerts, f.gotStore.Dir())
	}
	if !strings.Contains(out.String(), "(serve mode)") || !strings.Contains(out.String(), "alerts file: "+alerts) {
		t.Fatalf("banner: %s", out.String())
	}

	sigs <- syscall.SIGTERM
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("code = %d, want 0; stderr: %s", code, errb.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM did not stop serve")
	}
	if !strings.Contains(out.String(), "stopping") {
		t.Fatalf("no stop line: %s", out.String())
	}
	waitFor(t, "the web to close", 5*time.Second, func() bool {
		_, err := http.Get(url)
		return err != nil
	})
}

// The bare run is the local experience: the alerts file lands in data/ next
// to the program, and the mode default is exported so every resolution in
// the process sees the same path.
func TestForegroundLocalUsesDataDirectory(t *testing.T) {
	f := &fakeFactory{}
	installFactory(t, f)
	sigs := signalWaiter(t)
	tmp := t.TempDir()
	old := exePath
	exePath = func() (string, error) { return filepath.Join(tmp, "alert"), nil }
	t.Cleanup(func() { exePath = old })
	t.Setenv("ALERTS_FILE", "")       // unset: the mode default applies
	t.Setenv("ALERT_CONFIG_DIR", tmp) // config/ next to nothing: pin the directory

	var out, errb syncBuffer
	done := runForegroundAsync(foregroundOptions{
		mode: modeLocal, dir: tmp,
		streams: cli.Streams{Stdout: &out, Stderr: &errb},
	})
	waitForResident(t, f)
	alerts := filepath.Join(tmp, "data", "alerts.ndjson")
	if f.gotAlerts != alerts {
		t.Fatalf("alerts file = %q, want %q", f.gotAlerts, alerts)
	}
	if got := os.Getenv("ALERTS_FILE"); got != alerts {
		t.Fatalf("ALERTS_FILE = %q, want the injected mode default %q", got, alerts)
	}
	if _, err := os.Stat(alerts); err != nil {
		t.Fatalf("the local alerts file was not created: %v", err)
	}
	if !strings.Contains(out.String(), "(local mode)") {
		t.Fatalf("banner: %s", out.String())
	}
	sigs <- syscall.SIGINT
	if code := <-done; code != 0 {
		t.Fatalf("code = %d; stderr: %s", code, errb.String())
	}
}

// resolveAlertsFile: the environment wins, then settings.json, then the mode
// default — and only the mode default is reported as injected.
func TestResolveAlertsFilePriority(t *testing.T) {
	dir := t.TempDir()
	store, err := conf.Open(conf.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	old := exePath
	exePath = func() (string, error) { return filepath.Join(dir, "alert"), nil }
	t.Cleanup(func() { exePath = old })

	t.Setenv("ALERTS_FILE", "")
	path, injected := resolveAlertsFile(store, modeServe)
	if path != "/var/log/alerts/alerts.ndjson" || !injected {
		t.Fatalf("serve default: %q injected %v", path, injected)
	}
	path, injected = resolveAlertsFile(store, modeLocal)
	if path != filepath.Join(dir, "data", "alerts.ndjson") || !injected {
		t.Fatalf("local default: %q injected %v", path, injected)
	}

	set := `{"alerts_file": "/tmp/from-settings.ndjson"}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(set), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	path, injected = resolveAlertsFile(store, modeServe)
	if path != "/tmp/from-settings.ndjson" || injected {
		t.Fatalf("settings.json priority: %q injected %v", path, injected)
	}

	t.Setenv("ALERTS_FILE", "/tmp/from-env.ndjson")
	path, injected = resolveAlertsFile(store, modeServe)
	if path != "/tmp/from-env.ndjson" || injected {
		t.Fatalf("environment priority: %q injected %v", path, injected)
	}
}

// A taken web port is a warning; the sender keeps delivering and the
// foreground still exits 0 on the signal.
func TestForegroundPortConflictKeepsDelivering(t *testing.T) {
	f := &fakeFactory{}
	installFactory(t, f)
	sigs := signalWaiter(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	port := taken.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	alerts := filepath.Join(t.TempDir(), "alerts.ndjson")
	writeSettings(t, dir, fmt.Sprintf(`{"alerts_file": %q, "web_listen": "127.0.0.1:%d"}`, alerts, port))
	var out, errb syncBuffer
	done := runForegroundAsync(foregroundOptions{
		mode: modeServe, dir: dir,
		streams: cli.Streams{Stdout: &out, Stderr: &errb},
	})
	waitForResident(t, f)
	if !strings.Contains(errb.String(), "cannot listen on") || !strings.Contains(errb.String(), "keeps delivering") {
		t.Fatalf("stderr %q", errb.String())
	}
	if strings.Contains(out.String(), "web: serving") {
		t.Fatalf("the web started on a taken port: %s", out.String())
	}
	sigs <- syscall.SIGTERM
	if code := <-done; code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
}

// The web of the foreground only ever listens on the loopback: a wildcard or
// external web_listen starts no web (and reports it), while delivery goes on.
func TestForegroundRefusesNonLoopbackListen(t *testing.T) {
	f := &fakeFactory{}
	installFactory(t, f)
	sigs := signalWaiter(t)
	dir := t.TempDir()
	alerts := filepath.Join(t.TempDir(), "alerts.ndjson")
	writeSettings(t, dir, fmt.Sprintf(`{"alerts_file": %q, "web_listen": "0.0.0.0:8099"}`, alerts))
	var out, errb syncBuffer
	done := runForegroundAsync(foregroundOptions{
		mode: modeServe, dir: dir,
		streams: cli.Streams{Stdout: &out, Stderr: &errb},
	})
	waitForResident(t, f)
	if !strings.Contains(errb.String(), "not a loopback address") {
		t.Fatalf("stderr %q", errb.String())
	}
	if strings.Contains(out.String(), "web: serving") {
		t.Fatalf("the web started on a wildcard address: %s", out.String())
	}
	sigs <- syscall.SIGTERM
	if code := <-done; code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
}

// settings.json "web": false starts no web; the --web flag wins over both
// the file and its default.
func TestForegroundWebOnOff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		flag     string
		wantOn   bool
	}{
		{"off in settings", `{"web": false, "web_listen": "127.0.0.1:0"}`, "", false},
		{"flag off wins", `{"web_listen": "127.0.0.1:0"}`, "off", false},
		{"flag on wins over settings", `{"web": false, "web_listen": "127.0.0.1:0"}`, "on", true},
		{"default on", `{"web_listen": "127.0.0.1:0"}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeFactory{}
			installFactory(t, f)
			sigs := signalWaiter(t)
			dir := t.TempDir()
			alerts := filepath.Join(t.TempDir(), "alerts.ndjson")
			set := strings.TrimSuffix(tc.settings, "}")
			writeSettings(t, dir, fmt.Sprintf(`%s, "alerts_file": %q}`, set, alerts))
			var out, errb syncBuffer
			done := runForegroundAsync(foregroundOptions{
				mode: modeServe, dir: dir, web: tc.flag,
				streams: cli.Streams{Stdout: &out, Stderr: &errb},
			})
			waitForResident(t, f)
			if tc.wantOn && !strings.Contains(out.String(), "web: serving") {
				t.Fatalf("web off although on: %s / %s", out.String(), errb.String())
			}
			if !tc.wantOn && !strings.Contains(out.String(), "web: off") {
				t.Fatalf("web on although off: %s / %s", out.String(), errb.String())
			}
			sigs <- syscall.SIGTERM
			if code := <-done; code != 0 {
				t.Fatalf("code = %d", code)
			}
		})
	}
}

// A configuration set that does not validate stops the foreground with the
// file named, and the files are left as they are.
func TestForegroundBadConfigStops(t *testing.T) {
	dir := t.TempDir()
	if _, err := conf.Open(conf.Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "channels.json"), []byte(`[not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := runForeground(foregroundOptions{
		mode: modeServe, dir: dir,
		streams: cli.Streams{Stdout: &out, Stderr: &errb},
	})
	if code != 1 || !strings.Contains(errb.String(), "channels.json") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	after, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("the configuration files were touched")
	}
}

// Flag surface: an unexpected argument or a bad --web value is a usage
// error, and the bare flag form routes through the same runner.
func TestForegroundFlagErrors(t *testing.T) {
	if code, _, errb := serveCommandArgs("extra"); code != 2 || !strings.Contains(errb, "unexpected argument") {
		t.Fatalf("serve extra arg: code %d err %q", code, errb)
	}
	if code, _, errb := serveCommandArgs("--web", "maybe"); code != 2 || !strings.Contains(errb, "wants on or off") {
		t.Fatalf("serve bad web: code %d err %q", code, errb)
	}
	if code, _, errb := localCommandArgs("serve"); code != 2 || !strings.Contains(errb, "unexpected argument") {
		t.Fatalf("bare positional: code %d err %q", code, errb)
	}
}

func serveCommandArgs(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := serveCommand(args, cli.Streams{Stdout: &out, Stderr: &errb})
	return code, out.String(), errb.String()
}

func localCommandArgs(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := localCommand(args, cli.Streams{Stdout: &out, Stderr: &errb})
	return code, out.String(), errb.String()
}
