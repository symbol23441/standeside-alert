package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStatusOfAnInstalledService(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)

	if _, err := m.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	// Data to report on: 40 bytes of alerts, the cursor at 35, and four
	// alerts waiting in two retry queues.
	body := strings.Repeat("x", 40) + "\n"
	if err := os.WriteFile(alerts, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(filepath.Dir(alerts), ".alert-dispatch.state")
	stateJSON := `{"inode": 1, "offset": 35, "consecutive_failures": 0, "retry": {"2": [{}, {}], "5": [{}, {}]}}`
	if err := os.WriteFile(state, []byte(stateJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := m.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Installed || !st.Active || st.ActiveState != "active" {
		t.Errorf("Installed/Active/ActiveState = %v/%v/%q", st.Installed, st.Active, st.ActiveState)
	}
	if !st.Enabled || !st.Linger {
		t.Errorf("Enabled/Linger = %v/%v, want true/true", st.Enabled, st.Linger)
	}
	if st.Version != h.version {
		t.Errorf("Version = %q, want %q", st.Version, h.version)
	}
	if st.AlertsFile != alerts || st.AlertsBytes != int64(len(body)) {
		t.Errorf("AlertsFile/AlertsBytes = %q/%d, want %q/%d", st.AlertsFile, st.AlertsBytes, alerts, len(body))
	}
	if st.Cursor != 35 {
		t.Errorf("Cursor = %d, want 35", st.Cursor)
	}
	if st.BacklogBytes != int64(len(body)-35) {
		t.Errorf("BacklogBytes = %d, want %d", st.BacklogBytes, len(body)-35)
	}
	if st.RetryQueued != 4 {
		t.Errorf("RetryQueued = %d, want 4", st.RetryQueued)
	}
	if st.WebURL != "http://127.0.0.1:8099" {
		t.Errorf("WebURL = %q", st.WebURL)
	}
	joined := strings.Join(st.Lines, "\n")
	for _, want := range []string{"active", st.Version, alerts, "backlog", "retry queue", st.WebURL, m.ConfigDir()} {
		if !strings.Contains(joined, want) {
			t.Errorf("status lines do not mention %q:\n%s", want, joined)
		}
	}
}

func TestStatusReportsUnknownWhenThereIsNoData(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	_ = alerts
	m := newTestManager(t, h)
	if _, err := m.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}

	st, err := m.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.AlertsBytes != -1 || st.Cursor != -1 || st.BacklogBytes != -1 {
		t.Errorf("AlertsBytes/Cursor/BacklogBytes = %d/%d/%d, want -1/-1/-1", st.AlertsBytes, st.Cursor, st.BacklogBytes)
	}
	joined := strings.Join(st.Lines, "\n")
	if strings.Contains(joined, "backlog") {
		t.Errorf("status lines report a backlog without data:\n%s", joined)
	}
	if strings.Contains(joined, "retry queue") {
		t.Errorf("status lines report a retry queue without a state file:\n%s", joined)
	}
}

func TestStatusChangesNothingWhenNothingIsInstalled(t *testing.T) {
	h := newFakeHost(t)
	m, err := New(Options{
		Program:   filepath.Join(h.dir, "bin", "alert"),
		ConfigDir: filepath.Join(h.dir, "config"),
		Home:      h.dir,
		Getenv:    func(string) string { return "" },
		Runner:    h,
		Dial:      func(string) error { return nil },
		Sleep:     func(time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	st, err := m.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Installed {
		t.Error("Installed = true, want false")
	}
	joined := strings.Join(st.Lines, "\n")
	if !strings.Contains(joined, "not installed") || !strings.Contains(joined, "missing") {
		t.Errorf("status lines %q do not say what is missing", joined)
	}
	// Status is read-only: it must not have created the configuration
	// directory or run any state-changing command.
	if _, err := os.Stat(m.ConfigDir()); !os.IsNotExist(err) {
		t.Errorf("Status created the configuration directory: %v", err)
	}
	for _, c := range h.log {
		verb, ok := strings.CutPrefix(c, "systemctl --user ")
		if !ok {
			continue
		}
		first := strings.Fields(verb)[0]
		switch first {
		case "enable", "disable", "start", "stop", "restart", "daemon-reload":
			t.Errorf("Status ran %q", c)
		}
	}
}

func TestStatusReportsAnInactiveService(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	if _, err := m.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	h.active = "inactive"

	st, err := m.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Active || st.ActiveState != "inactive" {
		t.Errorf("Active/ActiveState = %v/%q, want false/inactive", st.Active, st.ActiveState)
	}
	if !strings.Contains(strings.Join(st.Lines, "\n"), "inactive") {
		t.Errorf("status lines do not name the state:\n%s", strings.Join(st.Lines, "\n"))
	}
}

func TestStatusReportsABrokenConfiguration(t *testing.T) {
	h := newFakeHost(t)
	m := newTestManager(t, h)
	if err := os.MkdirAll(m.ConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.ConfigDir(), "settings.json"), []byte(`{"rotate": "yes please"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A broken unit alone is not enough for a status error; the broken
	// configuration is.
	if err := os.MkdirAll(m.unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.unitPath, []byte("[Service]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := m.Status()
	if err == nil || !strings.Contains(err.Error(), m.ConfigDir()) {
		t.Errorf("Status error %v does not name the broken configuration", err)
	}
}

func TestWebURL(t *testing.T) {
	for _, tt := range []struct{ listen, want string }{
		{"127.0.0.1:8099", "http://127.0.0.1:8099"},
		{"localhost:8099", "http://localhost:8099"},
		{"[::1]:8099", "http://[::1]:8099"},
		{":8099", "http://127.0.0.1:8099"},
		{"0.0.0.0:8099", "http://127.0.0.1:8099"},
	} {
		if got := webURL(tt.listen); got != tt.want {
			t.Errorf("webURL(%q) = %q, want %q", tt.listen, got, tt.want)
		}
	}
}

func TestReadState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if err := os.WriteFile(path, []byte(`{"inode": 1, "offset": 12, "retry": {"1": [{}], "3": [{}, {}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	offset, queued := readState(path)
	if offset != 12 || queued != 3 {
		t.Errorf("readState = %d/%d, want 12/3", offset, queued)
	}

	if err := os.WriteFile(path, []byte(`{"inode": 1, "offset": 30}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if offset, queued = readState(path); offset != 30 || queued != 0 {
		t.Errorf("readState without retry = %d/%d, want 30/0", offset, queued)
	}

	if offset, queued = readState(filepath.Join(dir, "missing")); offset != -1 || queued != -1 {
		t.Errorf("readState of a missing file = %d/%d, want -1/-1", offset, queued)
	}
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if offset, queued = readState(path); offset != -1 || queued != -1 {
		t.Errorf("readState of junk = %d/%d, want -1/-1", offset, queued)
	}
}

func TestUnitArgQuotesOnlyWhenNeeded(t *testing.T) {
	for _, tt := range []struct{ path, want string }{
		{"/usr/local/bin/alert", "/usr/local/bin/alert"},
		{"/opt/my tools/alert", `"/opt/my tools/alert"`},
		{`/opt/we"ird/alert`, `"/opt/we\"ird/alert"`},
	} {
		if got := unitArg(tt.path); got != tt.want {
			t.Errorf("unitArg(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestNewResolvesThePaths(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	program := filepath.Join(home, "bin", "alert")

	// The config directory falls back to ALERT_CONFIG_DIR, then to config/
	// next to the program; the unit directory honours XDG_CONFIG_HOME.
	env["ALERT_CONFIG_DIR"] = "/tmp/alert-config-from-env"
	env["XDG_CONFIG_HOME"] = filepath.Join(home, "xdg")
	m, err := New(Options{Program: program, Home: home, Getenv: getenv, Runner: newFakeHost(t)})
	if err != nil {
		t.Fatal(err)
	}
	if m.ConfigDir() != "/tmp/alert-config-from-env" {
		t.Errorf("ConfigDir = %q, want the ALERT_CONFIG_DIR value", m.ConfigDir())
	}
	if m.UnitPath() != filepath.Join(home, "xdg", "systemd", "user", unitName) {
		t.Errorf("UnitPath = %q, want it under XDG_CONFIG_HOME", m.UnitPath())
	}
	if m.Program() != program {
		t.Errorf("Program = %q, want %q", m.Program(), program)
	}

	env["ALERT_CONFIG_DIR"] = ""
	m, err = New(Options{Program: program, Home: home, Getenv: getenv, Runner: newFakeHost(t)})
	if err != nil {
		t.Fatal(err)
	}
	if m.ConfigDir() != filepath.Join(filepath.Dir(program), "config") {
		t.Errorf("ConfigDir = %q, want config/ next to the program", m.ConfigDir())
	}

	// A relative program path is made absolute, against the current
	// directory like every other relative path in Go.
	m, err = New(Options{Program: "alert-relative", Home: home, Getenv: getenv, Runner: newFakeHost(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(m.Program()) {
		t.Errorf("Program = %q, want an absolute path", m.Program())
	}
}

func TestSystemRunnerRefusesOffLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("this machine is Linux; the refusal is for the other systems")
	}
	var r Runner = systemRunner{}
	_, err := r.Run("systemctl", "--version")
	if err == nil || !strings.Contains(err.Error(), "Linux") {
		t.Errorf("systemRunner error %v does not refuse on %s", err, runtime.GOOS)
	}
}
