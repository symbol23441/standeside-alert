package service

import (
	"fmt"
	"os"
)

// Start starts the service now. Boot start-up is part of Install, not of
// Start.
func (m *Manager) Start() error {
	if _, err := m.systemctl("start", unitName); err != nil {
		return fmt.Errorf("%v\n    check: journalctl --user -u %s -n 20", err, unitName)
	}
	return nil
}

// Stop stops the service. The alerts file, the cursor and the retry queue
// are untouched: the next start continues where this one stopped.
func (m *Manager) Stop() error {
	if _, err := m.systemctl("stop", unitName); err != nil {
		return fmt.Errorf("%v\n    check: systemctl --user status %s", err, unitName)
	}
	return nil
}

// Restart restarts the service: the way an upgrade keeps the cursor and the
// configuration — replace the program, then restart.
func (m *Manager) Restart() error {
	if _, err := m.systemctl("restart", unitName); err != nil {
		return fmt.Errorf("%v\n    check: journalctl --user -u %s -n 20", err, unitName)
	}
	return nil
}

// Uninstall stops and disables the service and removes the unit file.
// Everything the user owns stays: the configuration directory, the alerts
// file, the cursor and the retry queue are not touched. Uninstalling a
// service that is not installed does nothing and is not an error.
func (m *Manager) Uninstall() (*Report, error) {
	rep := &Report{UnitPath: m.unitPath, ConfigDir: m.configDir}
	if _, err := os.Lstat(m.unitPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("cannot look at %s: %v", m.unitPath, err)
		}
		rep.Lines = append(rep.Lines, "not installed: no unit at "+m.unitPath+", nothing to do")
		return rep, nil
	}
	if _, err := m.systemctl("disable", "--now", unitName); err != nil {
		// systemd may never have seen the unit (written by hand, or the user
		// manager restarted): stopping is best-effort, removing the file is
		// what counts.
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("systemctl --user disable --now %s: %v (removing the unit anyway)", unitName, err))
	}
	if err := os.Remove(m.unitPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("cannot remove %s: %v", m.unitPath, err)
	}
	if _, err := m.systemctl("daemon-reload"); err != nil {
		return nil, fmt.Errorf("systemd reload: %v", err)
	}
	rep.Lines = append(rep.Lines,
		"done  removed "+m.unitPath,
		"kept: the configuration in "+m.configDir+" and the alerts file, cursor and retry queue are untouched")
	return rep, nil
}
