package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInstallSetsUpUnitAndStarts(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)

	rep, err := m.Install()
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	// The unit follows the ExecStart convention: absolute program path,
	// serve, --config-dir, absolute directory.
	unit, err := os.ReadFile(m.UnitPath())
	if err != nil {
		t.Fatalf("unit file: %v", err)
	}
	wantExec := "ExecStart=" + m.Program() + " serve --config-dir " + m.ConfigDir() + "\n"
	if !strings.Contains(string(unit), wantExec) {
		t.Errorf("unit does not hold ExecStart %q:\n%s", wantExec, unit)
	}
	if !strings.Contains(string(unit), "WantedBy=default.target") {
		t.Errorf("unit does not enable at boot:\n%s", unit)
	}
	if !strings.Contains(string(unit), "Restart=on-failure") {
		t.Errorf("unit does not restart on failure:\n%s", unit)
	}

	// The steps systemd needs ran, in the order install wrote them.
	h.ran(t, "systemctl --user daemon-reload")
	h.ran(t, "systemctl --user enable --now alert.service")
	pos := func(cmdline string) int {
		for i, c := range h.log {
			if c == cmdline {
				return i
			}
		}
		return -1
	}
	if pos("systemctl --user daemon-reload") > pos("systemctl --user enable --now alert.service") {
		t.Errorf("daemon-reload ran after enable: %v", h.log)
	}

	// The alert directory was prepared inside the simulated home.
	if fi, err := os.Stat(filepath.Dir(alerts)); err != nil || !fi.IsDir() {
		t.Errorf("alert directory %s: %v", filepath.Dir(alerts), err)
	}

	// The report says what the spec asks the install output to say.
	if rep.Version != h.version {
		t.Errorf("Version = %q, want %q", rep.Version, h.version)
	}
	if rep.AlertsFile != alerts {
		t.Errorf("AlertsFile = %q, want %q", rep.AlertsFile, alerts)
	}
	if rep.ConfigDir != m.ConfigDir() || rep.UnitPath != m.UnitPath() {
		t.Errorf("report paths = %q %q, want %q %q", rep.ConfigDir, rep.UnitPath, m.ConfigDir(), m.UnitPath())
	}
	if !rep.WebOK || rep.WebURL != "http://127.0.0.1:8099" {
		t.Errorf("WebOK/WebURL = %v %q, want true http://127.0.0.1:8099", rep.WebOK, rep.WebURL)
	}
	if !rep.Linger {
		t.Errorf("Linger = false, want true")
	}
	if !strings.Contains(rep.NextStep, "alert web") {
		t.Errorf("NextStep %q does not name the web command", rep.NextStep)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", rep.Warnings)
	}
}

func TestInstallIsIdempotentAndKeepsData(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)

	// Existing data from an earlier life: a configured channel in
	// channels.json and one alert line in the alerts file.
	channels := filepath.Join(m.ConfigDir(), "channels.json")
	if err := os.WriteFile(channels, []byte(`{"next_id": 4, "channels": [{"id": 2, "name": "ops", "type": "feishu", "enabled": true, "config": {"ALERT_FEISHU_WEBHOOK": "https://example.invalid/hook"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(alerts), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alerts, []byte(`{"ts":"2026-01-01T00:00:00Z","kind":"x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if _, err := m.Install(); err != nil {
			t.Fatalf("Install run %d: %v", i+1, err)
		}
	}
	got, err := os.ReadFile(channels)
	if err != nil || !strings.Contains(string(got), `"id": 2`) {
		t.Errorf("channels.json was not kept as it was: %v\n%s", err, got)
	}
	got, err = os.ReadFile(alerts)
	if err != nil || len(got) == 0 {
		t.Errorf("alerts file was not kept as it was: %v", err)
	}
}

func TestInstallQuotesPathsInExecStart(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config dir"))
	// A program path with a space would split the ExecStart line.
	m, err := New(Options{
		Program:   filepath.Join(h.dir, "app bin", "my alert"),
		ConfigDir: filepath.Join(h.dir, "config dir"),
		Home:      h.dir,
		Getenv:    func(string) string { return "" },
		Runner:    h,
		Dial:      func(string) error { return nil },
		Sleep:     func(time.Duration) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	unit, err := os.ReadFile(m.UnitPath())
	if err != nil {
		t.Fatal(err)
	}
	want := `ExecStart="` + m.Program() + `" serve --config-dir "` + m.ConfigDir() + `"`
	if !strings.Contains(string(unit), want) {
		t.Errorf("unit does not quote the spaced paths; want %q in:\n%s", want, unit)
	}
}

func TestInstallRefusesBrokenConfig(t *testing.T) {
	h := newFakeHost(t)
	_ = writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	// A number field holding a string does not validate.
	if err := os.WriteFile(filepath.Join(m.ConfigDir(), "settings.json"), []byte(`{"batch_max": "many"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := m.Install()
	if err == nil {
		t.Fatalf("Install succeeded on a broken configuration: %+v", rep)
	}
	if !strings.Contains(err.Error(), m.ConfigDir()) {
		t.Errorf("error %v does not name the configuration directory", err)
	}
	if _, ok := indexOf(h.log, "systemctl --user enable --now alert.service"); ok {
		t.Errorf("the service was enabled despite the broken configuration: %v", h.log)
	}
}

func TestInstallCreatesAlertsDirThroughRoot(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	// The parent directory is not ours: the plain install fails, sudo does it.
	h.refusePlainInstall = true

	if _, err := m.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	dir := filepath.Dir(alerts)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("alert directory not created: %v", err)
	}
	h.ran(t, "install -d -m 0755 "+dir)
	sudo := fmt.Sprintf("sudo -n install -d -o %s -g %s -m 0755 %s", userName(), userGroup(), dir)
	h.ran(t, sudo)
}

func TestInstallReportsManualCommandWhenRootIsOut(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	h.refusePlainInstall = true
	h.sudoNeedsPassword = true

	_, err := m.Install()
	if err == nil {
		t.Fatal("Install succeeded although the alert directory cannot be created")
	}
	dir := filepath.Dir(alerts)
	for _, want := range []string{dir, "sudo install -d -o", "-m 0755"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestInstallWarnsWhenLingerCannotBeSet(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	h.linger = "no"
	h.sudoNeedsPassword = true

	rep, err := m.Install()
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if rep.Linger {
		t.Error("Linger = true, want false")
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "linger") || !strings.Contains(rep.Warnings[0], "loginctl enable-linger") {
		t.Errorf("warnings %v do not tell linger and its manual command", rep.Warnings)
	}
	h.ran(t, "sudo -n loginctl enable-linger "+userName())
}

func TestInstallFailsWhenServiceDoesNotComeUp(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	h.active = "failed"

	rep, err := m.Install()
	if err == nil {
		t.Fatalf("Install succeeded although the service is %q: %+v", h.active, rep)
	}
	if !strings.Contains(err.Error(), "failed") || !strings.Contains(err.Error(), "journalctl --user -u alert.service") {
		t.Errorf("error %q does not name the state and the journal command", err)
	}
	// What ran is kept: the unit and the enablement stay.
	if _, err := os.Stat(m.UnitPath()); err != nil {
		t.Errorf("unit file was removed after the failed self-check: %v", err)
	}
	h.ran(t, "systemctl --user enable --now alert.service")
}

func TestInstallWarnsButContinuesWhenWebDoesNotAnswer(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	h.dialErr = os.ErrPermission // any dial failure; the real one is a taken port

	rep, err := m.Install()
	if err != nil {
		t.Fatalf("Install: %v (a web port conflict must not stop the install)", err)
	}
	if rep.WebOK {
		t.Error("WebOK = true, want false")
	}
	var warned bool
	for _, w := range rep.Warnings {
		if strings.Contains(w, rep.WebURL) && strings.Contains(w, "delivery continues") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("warnings %v do not report the web address and that delivery continues", rep.Warnings)
	}
	if !rep.Linger {
		t.Error("the rest of the install did not finish")
	}
}

func TestInstallRequiresAProgramThatAnswers(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	h.failVersion = true

	if _, err := m.Install(); err == nil || !strings.Contains(err.Error(), "--version") {
		t.Errorf("Install error %v does not say the program does not answer --version", err)
	}
}

func TestInstallReplacesASymlinkedUnit(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	_ = alerts
	m := newTestManager(t, h)
	// The linked-unit days left a symlink here; it must go, and the write
	// must never follow it.
	old := filepath.Join(h.dir, "elsewhere", "alert.service")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("[Service]\nExecStart=nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, m.unitPath); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	fi, err := os.Lstat(m.unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("the unit at %s is still a symlink", m.unitPath)
	}
	unit, _ := os.ReadFile(old)
	if strings.Contains(string(unit), "serve") {
		t.Errorf("the write followed the symlink and changed %s", old)
	}
}

// indexOf is the index of s in xs, and whether it is there at all.
func indexOf(xs []string, s string) (int, bool) {
	for i, x := range xs {
		if x == s {
			return i, true
		}
	}
	return -1, false
}
