package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartStopRestartRunTheirCommands(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)

	for _, step := range []struct {
		name string
		run  func() error
		cmd  string
	}{
		{"start", m.Start, "systemctl --user start alert.service"},
		{"stop", m.Stop, "systemctl --user stop alert.service"},
		{"restart", m.Restart, "systemctl --user restart alert.service"},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		h.ran(t, step.cmd)
	}
}

func TestStartFailureNamesTheJournal(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	h.failStart = true

	err := m.Start()
	if err == nil || !strings.Contains(err.Error(), "journalctl --user -u alert.service") {
		t.Errorf("Start error %v does not name the journal command", err)
	}
}

func TestRestartFailureNamesTheJournal(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	h.failStart = true // the fake fails the same way for restart

	err := m.Restart()
	if err == nil || !strings.Contains(err.Error(), "journalctl --user -u alert.service") {
		t.Errorf("Restart error %v does not name the journal command", err)
	}
}

func TestUninstallKeepsTheUserData(t *testing.T) {
	h := newFakeHost(t)
	alerts := writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)

	if _, err := m.Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := os.WriteFile(alerts, []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := m.Uninstall()
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Lstat(m.UnitPath()); !os.IsNotExist(err) {
		t.Errorf("unit file still there: %v", err)
	}
	h.ran(t, "systemctl --user disable --now alert.service")
	h.ran(t, "systemctl --user daemon-reload")
	for _, keep := range []string{m.ConfigDir(), alerts, filepath.Join(m.ConfigDir(), "channels.json")} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("user data %s did not survive the uninstall: %v", keep, err)
		}
	}
	joined := strings.Join(rep.Lines, "\n")
	if !strings.Contains(joined, m.ConfigDir()) {
		t.Errorf("uninstall lines %q do not say what was kept", joined)
	}
}

func TestUninstallWithoutAUnitIsNotAnError(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)

	rep, err := m.Uninstall()
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if len(rep.Lines) == 0 || !strings.Contains(rep.Lines[0], "not installed") {
		t.Errorf("lines %v do not say it was not installed", rep.Lines)
	}
	if len(h.log) != 0 {
		t.Errorf("nothing should have run, but the log holds: %v", h.log)
	}
}

func TestUninstallRemovesTheUnitEvenWhenSystemdDoesNotKnowIt(t *testing.T) {
	h := newFakeHost(t)
	writeSettings(t, h, filepath.Join(h.dir, "config"))
	m := newTestManager(t, h)
	if err := os.MkdirAll(m.unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.unitPath, []byte("[Service]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.failDisable = true

	rep, err := m.Uninstall()
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Lstat(m.unitPath); !os.IsNotExist(err) {
		t.Errorf("unit file still there: %v", err)
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "disable") {
		t.Errorf("warnings %v do not report the failed disable", rep.Warnings)
	}
	h.ran(t, "systemctl --user daemon-reload")
}
