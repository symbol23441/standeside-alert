package service

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"standeside-alert/internal/config"
)

// Report is what an install did: the paths and the web address for the
// caller, the steps, the warnings and the next step for the operator.
type Report struct {
	// Lines are the steps as they were done, in order.
	Lines []string
	// Warnings are the problems install continued past.
	Warnings []string
	// NextStep says what to do next, with the alert web command.
	NextStep string
	// Version is the program's --version output.
	Version string
	// UnitPath, ConfigDir and AlertsFile are the real paths install set up.
	UnitPath   string
	ConfigDir  string
	AlertsFile string
	// WebURL is the web address the service was expected to answer on, and
	// WebOK whether it did during the self-check.
	WebURL string
	WebOK  bool
	// Linger reports whether the service survives logout.
	Linger bool
}

// Install sets the service up, idempotently: run it again on an installed
// host and it verifies what it finds, replacing only what it owns, while
// the configuration and the alerts keep their content. The steps:
//
//  1. the program answers --version (the same program the unit starts);
//  2. the configuration directory is created or kept and validated as a
//     whole — a set that does not validate stops the install;
//  3. the alert directory exists, is owned by this user and writable;
//  4. linger is on, so the service survives logout;
//  5. the unit is written and systemd reloads it;
//  6. the service is enabled at boot and started now;
//  7. the self-check: the service must be active, the web is probed and its
//     answer reported (a taken web port is a warning; delivery continues).
func (m *Manager) Install() (*Report, error) {
	rep := &Report{UnitPath: m.unitPath, ConfigDir: m.configDir}

	version, err := m.programVersion()
	if err != nil {
		return nil, fmt.Errorf("cannot start %s (--version failed): %v", m.program, err)
	}
	rep.Version = version
	rep.Lines = append(rep.Lines, "ok  program "+m.program+" ("+version+")")

	store, err := config.Open(config.Options{Dir: m.configDir})
	if err != nil {
		return nil, fmt.Errorf("configuration %s: %v", m.configDir, err)
	}
	// The service runs under systemd with no ALERT_* environment, so the
	// paths are resolved from settings.json and the program defaults alone —
	// the same way the serve command resolves them there.
	res := store.Current().Settings.Resolved(func(string) string { return "" })
	rep.AlertsFile = res.AlertsFile
	rep.Lines = append(rep.Lines, "ok  configuration directory "+m.configDir)

	alertsDir := filepath.Dir(res.AlertsFile)
	if err := m.prepareAlertsDir(alertsDir); err != nil {
		return nil, err
	}
	rep.Lines = append(rep.Lines, "ok  alert directory "+alertsDir+" ("+res.AlertsFile+")")

	linger, warning := m.ensureLinger()
	rep.Linger = linger
	if warning != "" {
		rep.Warnings = append(rep.Warnings, warning)
	}

	if err := m.writeUnit(); err != nil {
		return nil, err
	}
	if _, err := m.systemctl("daemon-reload"); err != nil {
		return nil, fmt.Errorf("systemd reload: %v", err)
	}
	rep.Lines = append(rep.Lines, "done  unit written "+m.unitPath)

	if _, err := m.systemctl("enable", "--now", unitName); err != nil {
		return nil, fmt.Errorf("%v\n    check: journalctl --user -u %s -n 20", err, unitName)
	}
	rep.Lines = append(rep.Lines, "done  service enabled at boot and started")

	rep.WebURL = webURL(res.WebListen)
	state := m.waitActive()
	if state != "active" {
		return nil, fmt.Errorf("%s did not come up (state %s); what ran is kept, check: journalctl --user -u %s -n 20", unitName, state, unitName)
	}
	rep.Lines = append(rep.Lines, "ok  service active")
	if m.waitWeb(res.WebListen) {
		rep.WebOK = true
		rep.Lines = append(rep.Lines, "ok  web answering on "+rep.WebURL)
	} else {
		rep.Warnings = append(rep.Warnings, "the web is not answering on "+rep.WebURL+" yet: delivery continues, check the port or the journal (journalctl --user -u "+unitName+" -n 20)")
	}
	rep.NextStep = "open " + rep.WebURL + " from your computer and add a channel: alert web " + m.userAtHost()
	return rep, nil
}

// programVersion asks the program itself, through the same Runner every
// other command goes through: a program that cannot answer --version cannot
// be started by systemd either.
func (m *Manager) programVersion() (string, error) {
	out, err := m.runner.Run(m.program, "--version")
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(out)
	if s == "" {
		return "", fmt.Errorf("%s --version printed nothing", m.program)
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s, nil
}

// prepareAlertsDir makes the alert directory exist, owned by this user and
// writable, so writers never fail for want of a directory. A directory that
// already takes a probe file needs nothing. A missing or unwritable one is
// created with install -d, as this user when the parent allows it, through
// root otherwise; when even root is out of reach the error names the exact
// command to run by hand.
func (m *Manager) prepareAlertsDir(dir string) error {
	if writable(dir) {
		return nil
	}
	// Best effort as this user: works when the parent directory is ours.
	_, _ = m.runner.Run("install", "-d", "-m", "0755", dir)
	if writable(dir) {
		return nil
	}
	if _, err := m.privileged("install", "-d", "-o", userName(), "-g", userGroup(), "-m", "0755", dir); err != nil {
		return fmt.Errorf("cannot prepare the alert directory %s: %v", dir, err)
	}
	if writable(dir) {
		return nil
	}
	return fmt.Errorf("cannot prepare the alert directory %s: still not writable after install -d", dir)
}

// writable reports whether a file can be created in dir right now: the way
// writers append, the directory must allow it without further setup.
func writable(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	f, err := os.CreateTemp(dir, ".alert-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// ensureLinger turns linger on for this user: a systemd --user service only
// survives logout when it is on. It returns whether linger is on afterwards
// and, when it could not be turned on, the warning to show.
func (m *Manager) ensureLinger() (bool, string) {
	who := userName()
	if out, err := m.runner.Run("loginctl", "show-user", who, "-p", "Linger", "--value"); err == nil && strings.TrimSpace(out) == "yes" {
		return true, ""
	}
	if _, err := m.privileged("loginctl", "enable-linger", who); err != nil {
		return false, "the service stops at logout until linger is on: " + err.Error()
	}
	return true, ""
}

// writeUnit writes the unit file, replacing what an older install left. A
// symlink from the linked-unit days is removed first, so the write replaces
// the link and never whatever it points at.
func (m *Manager) writeUnit() error {
	if fi, err := os.Lstat(m.unitPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(m.unitPath); err != nil {
			return fmt.Errorf("cannot replace the symlink at %s: %v", m.unitPath, err)
		}
	}
	if err := os.MkdirAll(m.unitDir, 0o755); err != nil {
		return fmt.Errorf("cannot create %s: %v", m.unitDir, err)
	}
	if err := os.WriteFile(m.unitPath, []byte(m.unitContent()), 0o644); err != nil {
		return fmt.Errorf("cannot write %s: %v", m.unitPath, err)
	}
	return nil
}

// unitContent is the unit text. ExecStart is the one convention the
// unified entry and this package share: the absolute program path, the
// serve subcommand, then the absolute configuration directory.
func (m *Manager) unitContent() string {
	return `[Unit]
Description=Alert sender: read new alerts, aggregate and deliver to the channels
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=` + unitArg(m.program) + ` serve --config-dir ` + unitArg(m.configDir) + `
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
`
}

// unitArg quotes a path the way systemd's ExecStart parser expects when it
// contains characters that would otherwise split it: spaces, quotes, or a
// backslash.
func unitArg(p string) string {
	if strings.ContainsAny(p, " \t\n\"\\") {
		q := strings.ReplaceAll(p, `\`, `\\`)
		q = strings.ReplaceAll(q, `"`, `\"`)
		return `"` + q + `"`
	}
	return p
}

// waitActive polls is-active until the service reports active, at most ten
// rounds two hundred milliseconds apart, and returns the last state seen.
func (m *Manager) waitActive() string {
	state := "unknown"
	for i := 0; i < 10; i++ {
		if i > 0 {
			m.sleep(200 * time.Millisecond)
		}
		out, _ := m.systemctl("is-active", unitName)
		if s := strings.TrimSpace(out); s != "" {
			state = s
		}
		if state == "active" {
			break
		}
	}
	return state
}

// waitWeb dials the listen address until the web answers, at most ten
// rounds two hundred milliseconds apart.
func (m *Manager) waitWeb(listen string) bool {
	for i := 0; i < 10; i++ {
		if i > 0 {
			m.sleep(200 * time.Millisecond)
		}
		if m.dial(listen) == nil {
			return true
		}
	}
	return false
}

// userAtHost names this machine the way the web command takes it: user@host,
// with placeholders when either part is unknown.
func (m *Manager) userAtHost() string {
	who := "user"
	if u, err := user.Current(); err == nil && u.Username != "" {
		who = u.Username
	}
	where := "host"
	if h, err := os.Hostname(); err == nil && h != "" {
		where = h
	}
	return who + "@" + where
}
