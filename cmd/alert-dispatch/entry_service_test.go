package main

// Tests for the service subcommands. The systemd host is faked twice: the
// manager runs on a recorded command runner and a temporary home (the same
// seams internal/service tests use), and the entry's manager constructor is
// replaced so `alert install` and friends run without touching the machine.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"standeside-alert/internal/cli"
	"standeside-alert/internal/service"
)

// fakeRunner records every command and answers from a table.
type fakeRunner struct {
	mu       sync.Mutex
	commands []string
	answers  map[string]string
	fail     map[string]string
}

func (r *fakeRunner) Run(name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, key)
	for prefix, out := range r.answers {
		if strings.HasPrefix(key, prefix) {
			return out, nil
		}
	}
	if msg, ok := r.fail[key]; ok {
		return "", errors.New(msg)
	}
	return "", nil
}

func (r *fakeRunner) ran(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.commands {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// installFakeHost points the entry's manager constructor at a manager whose
// commands run against the fake systemd above, in home.
func installFakeHost(t *testing.T, home, program, configDir string) *fakeRunner {
	t.Helper()
	runner := &fakeRunner{
		answers: map[string]string{
			"loginctl show-user":                        "yes",
			"systemctl --user is-active alert.service":  "active\n",
			"systemctl --user is-enabled alert.service": "enabled\n",
			program + " --version":                      "alert " + version + "\n",
		},
	}
	m, err := service.New(service.Options{
		Program: program, ConfigDir: configDir, Home: home,
		Runner: runner,
		Getenv: func(string) string { return "" },
		Sleep:  func(time.Duration) {},
		Dial:   func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	old := newServiceManager
	newServiceManager = func(string) (*service.Manager, error) { return m, nil }
	t.Cleanup(func() { newServiceManager = old })
	return runner
}

func runService(name string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := serviceCommand(name, args, cli.Streams{Stdout: &out, Stderr: &errb})
	return code, out.String(), errb.String()
}

// The formal paths the install test needs: the alerts file inside the
// temporary configuration directory, so no system directory is touched.
func installSettings(t *testing.T, configDir string) {
	t.Helper()
	alerts := filepath.Join(configDir, "alerts.ndjson")
	settings := `{"alerts_file": ` + quote(alerts) + `, "web_listen": "127.0.0.1:8099"}`
	if err := os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
}

func quote(s string) string {
	b := []byte{'"'}
	for _, r := range s {
		if r == '"' || r == '\\' {
			b = append(b, '\\')
		}
		b = append(b, byte(r))
	}
	return string(append(b, '"'))
}

// install sets the unit up in the fake home, starts and self-checks it, and
// reports the real paths and the next step.
func TestServiceInstall(t *testing.T) {
	home, configDir := t.TempDir(), t.TempDir()
	installSettings(t, configDir)
	program := filepath.Join(home, "bin", "alert")
	runner := installFakeHost(t, home, program, configDir)

	code, out, errb := runService("install")
	if code != 0 || errb != "" {
		t.Fatalf("code %d stderr %q", code, errb)
	}
	unit := filepath.Join(home, ".config", "systemd", "user", "alert.service")
	data, err := os.ReadFile(unit)
	if err != nil {
		t.Fatalf("no unit written: %v", err)
	}
	if !strings.Contains(string(data), "ExecStart="+program+" serve --config-dir "+configDir) {
		t.Fatalf("unit ExecStart: %s", data)
	}
	if !runner.ran("systemctl --user enable --now alert.service") ||
		!runner.ran("systemctl --user daemon-reload") {
		t.Fatalf("systemctl commands: %v", runner.commands)
	}
	for _, want := range []string{
		"configuration directory " + configDir,
		"alert directory " + configDir + " (" + filepath.Join(configDir, "alerts.ndjson") + ")",
		"web answering on http://127.0.0.1:8099",
		"alert web ",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("install report misses %q:\n%s", want, out)
		}
	}
}

// status reports the service state and the data paths without changing
// anything; start/stop/restart map to systemctl; uninstall removes the unit
// and keeps the data.
func TestServiceLifecycle(t *testing.T) {
	home, configDir := t.TempDir(), t.TempDir()
	installSettings(t, configDir)
	program := filepath.Join(home, "bin", "alert")
	runner := installFakeHost(t, home, program, configDir)

	// The service is installed: the unit exists, systemd reports it active.
	unit := filepath.Join(home, ".config", "systemd", "user", "alert.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errb := runService("status"); code != 0 || errb != "" ||
		!strings.Contains(out, "service: active, enabled at boot") ||
		!strings.Contains(out, "configuration: "+configDir) ||
		!strings.Contains(out, "web: http://127.0.0.1:8099") {
		t.Fatalf("status: code %d out:\n%serr %q", code, out, errb)
	}

	if code, out, errb := runService("stop"); code != 0 || errb != "" || !strings.Contains(out, "stopped") {
		t.Fatalf("stop: code %d out %q err %q", code, out, errb)
	}
	if !runner.ran("systemctl --user stop alert.service") {
		t.Fatalf("commands: %v", runner.commands)
	}
	if code, _, _ := runService("start"); code != 0 {
		t.Fatal("start failed")
	}
	if code, _, _ := runService("restart"); code != 0 {
		t.Fatal("restart failed")
	}
	if !runner.ran("systemctl --user restart alert.service") {
		t.Fatalf("commands: %v", runner.commands)
	}

	code, out, errb := runService("uninstall")
	if code != 0 || errb != "" || !strings.Contains(out, "kept") {
		t.Fatalf("uninstall: code %d out %q err %q", code, out, errb)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatal("the unit survived uninstall")
	}
	if !runner.ran("systemctl --user disable --now alert.service") {
		t.Fatalf("commands: %v", runner.commands)
	}
	// The user's data survives.
	if _, err := os.Stat(configDir); err != nil {
		t.Fatalf("configuration directory removed: %v", err)
	}
}

// A service command that fails reports why and exits 1.
func TestServiceCommandFailure(t *testing.T) {
	home, configDir := t.TempDir(), t.TempDir()
	installSettings(t, configDir)
	runner := installFakeHost(t, home, filepath.Join(home, "alert"), configDir)
	runner.fail = map[string]string{"systemctl --user stop alert.service": "unit not loaded"}

	code, _, errb := runService("stop")
	if code != 1 || !strings.Contains(errb, "unit not loaded") {
		t.Fatalf("stop failure: code %d err %q", code, errb)
	}
}

// On a host without systemd the commands refuse with the message that says
// to run the foreground instead. (On Linux this test would run real
// systemctl commands, so it is skipped there.)
func TestServiceRefusesWithoutSystemd(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("would run real systemctl")
	}
	old := newServiceManager
	newServiceManager = func(dir string) (*service.Manager, error) {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		return service.New(service.Options{Program: exe, ConfigDir: dir, Getenv: os.Getenv})
	}
	t.Cleanup(func() { newServiceManager = old })

	var errb bytes.Buffer
	code := serviceCommand("install", nil, cli.Streams{Stdout: io.Discard, Stderr: &errb})
	if code != 1 || !strings.Contains(errb.String(), "Linux with systemd") {
		t.Fatalf("install: code %d err %q", code, errb.String())
	}
	errb.Reset()
	code = serviceCommand("status", nil, cli.Streams{Stdout: io.Discard, Stderr: &errb})
	// status works everywhere: without systemd it reports the local files.
	if code != 0 {
		t.Fatalf("status: code %d err %q", code, errb.String())
	}
}

// The unified dispatch reaches the service subcommands.
func TestEntryServiceDispatch(t *testing.T) {
	home, configDir := t.TempDir(), t.TempDir()
	installSettings(t, configDir)
	installFakeHost(t, home, filepath.Join(home, "alert"), configDir)
	var out, errb bytes.Buffer
	code := entryMain([]string{"alert", "status"}, cli.Streams{Stdout: &out, Stderr: &errb})
	if code != 0 || !strings.Contains(out.String(), "configuration: "+configDir) {
		t.Fatalf("dispatch status: code %d out %q err %q", code, out.String(), errb.String())
	}
	code, _, errMsg := runEntry("status", "extra")
	if code != 2 || !strings.Contains(errMsg, "unexpected argument") {
		t.Fatalf("extra arg: code %d err %q", code, errMsg)
	}
}
