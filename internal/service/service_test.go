package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeHost records every command the manager runs and answers the way a
// Linux host would, so a test runs the whole systemd user service in
// memory. Nothing here touches the machine outside dir: that is the
// simulated home, where install -d really creates its directory.
type fakeHost struct {
	dir     string // the simulated home
	version string // the answer to <program> --version
	active  string // the answer to systemctl --user is-active
	enabled string // the answer to systemctl --user is-enabled
	linger  string // the answer to loginctl show-user ... Linger

	// The knobs a test sets to simulate a misbehaving host:
	refusePlainInstall bool // install -d without sudo fails: the parent is not ours
	sudoNeedsPassword  bool // sudo -n fails: nobody is there to type one
	failVersion        bool // the program does not answer --version
	failEnable         bool // systemctl --user enable --now fails
	failDisable        bool // systemctl --user disable --now fails
	failStart          bool // systemctl --user start/stop/restart fails
	dialErr            error

	log []string
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	return &fakeHost{
		dir:     t.TempDir(),
		version: "alert test (alertwriter 1.0.0)",
		active:  "active",
		enabled: "enabled",
		linger:  "yes",
	}
}

// Run implements service.Runner.
func (f *fakeHost) Run(name string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	switch {
	case len(args) == 1 && args[0] == "--version":
		f.record("%s --version", name)
		if f.failVersion {
			return "", fmt.Errorf("exit status 1")
		}
		return f.version + "\n", nil
	case name == "systemctl":
		return f.systemctl(joined, args)
	case name == "loginctl":
		return f.loginctl(joined, args)
	case name == "install":
		return f.install(joined, args)
	case name == "sudo":
		return f.sudo(joined, args)
	}
	f.record("%s %s", name, joined)
	return "", fmt.Errorf("fakeHost: unexpected command %s %s", name, joined)
}

func (f *fakeHost) systemctl(joined string, args []string) (string, error) {
	f.record("systemctl %s", joined)
	rest := args[1:] // drop --user
	if len(rest) == 0 {
		return "", fmt.Errorf("fakeHost: unexpected systemctl call: %s", joined)
	}
	switch rest[0] {
	case "is-active":
		if f.active == "active" {
			return "active\n", nil
		}
		// Real systemctl exits non-zero for every other state.
		return f.active + "\n", fmt.Errorf("exit status 3")
	case "is-enabled":
		if strings.HasPrefix(f.enabled, "enabled") {
			return f.enabled + "\n", nil
		}
		return f.enabled + "\n", fmt.Errorf("exit status 1")
	case "enable":
		if f.failEnable {
			return "", fmt.Errorf("exit status 1: Job for alert.service failed")
		}
	case "disable":
		if f.failDisable {
			return "", fmt.Errorf("exit status 1: Unit alert.service not loaded")
		}
	case "start", "stop", "restart":
		if f.failStart {
			return "", fmt.Errorf("exit status 1: Job for alert.service failed")
		}
	}
	return "", nil
}

func (f *fakeHost) loginctl(joined string, args []string) (string, error) {
	f.record("loginctl %s", joined)
	if len(args) > 0 && args[0] == "show-user" {
		return f.linger + "\n", nil
	}
	// enable-linger: turn it on in the simulation.
	f.linger = "yes"
	return "", nil
}

func (f *fakeHost) install(joined string, args []string) (string, error) {
	f.record("install %s", joined)
	if f.refusePlainInstall {
		return "", fmt.Errorf("exit status 1: install: cannot create directory '%s': Permission denied", target(args))
	}
	return "", f.mkdir(args)
}

func (f *fakeHost) sudo(joined string, args []string) (string, error) {
	f.record("sudo %s", joined)
	if len(args) < 2 {
		return "", fmt.Errorf("fakeHost: unexpected sudo call: %s", joined)
	}
	if f.sudoNeedsPassword {
		return "", fmt.Errorf("exit status 1: sudo: a password is required")
	}
	switch args[1] {
	case "loginctl":
		f.linger = "yes"
		return "", nil
	case "install":
		return "", f.mkdir(args[2:])
	}
	return "", fmt.Errorf("fakeHost: unexpected sudo command: %s", joined)
}

// mkdir creates the directory an install -d asks for, but only inside the
// simulated home: anything else would mean the test leaks onto the machine.
func (f *fakeHost) mkdir(args []string) error {
	t := target(args)
	if t != f.dir && !strings.HasPrefix(t, f.dir+string(filepath.Separator)) {
		return fmt.Errorf("fakeHost: refusing to create %s outside the simulated home", t)
	}
	return os.MkdirAll(t, 0o755)
}

// target is the path argument of an install -d command.
func target(args []string) string {
	if n := len(args); n > 0 {
		return args[n-1]
	}
	return ""
}

func (f *fakeHost) record(format string, a ...any) {
	f.log = append(f.log, fmt.Sprintf(format, a...))
}

// ran reports whether the exact command line was run.
func (f *fakeHost) ran(t *testing.T, cmdline string) {
	t.Helper()
	for _, c := range f.log {
		if c == cmdline {
			return
		}
	}
	t.Fatalf("command %q was not run; the log holds:\n%s", cmdline, strings.Join(f.log, "\n"))
}

// newTestManager builds a manager over the simulated host: the program, the
// configuration directory and the home live inside it, the environment is
// empty, and the web probe and the waits are instant.
func newTestManager(t *testing.T, h *fakeHost) *Manager {
	t.Helper()
	m, err := New(Options{
		Program:   filepath.Join(h.dir, "bin", "alert"),
		ConfigDir: filepath.Join(h.dir, "config"),
		Home:      h.dir,
		Getenv:    func(string) string { return "" },
		Runner:    h,
		Dial:      func(string) error { return h.dialErr },
		Sleep:     func(time.Duration) {},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m
}

// writeSettings points the alerts file inside the simulated home, so the
// alert directory is a directory the fake host may create. Everything else
// stays default.
func writeSettings(t *testing.T, h *fakeHost, configDir string) string {
	t.Helper()
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	alerts := filepath.Join(h.dir, "log", "alerts.ndjson")
	settings := fmt.Sprintf(`{"alerts_file": %q}`, alerts)
	if err := os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	return alerts
}
