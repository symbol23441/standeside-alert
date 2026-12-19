package service

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"standeside-alert/internal/config"
)

// Status is the state of the service and of the data it works on. Numbers
// the manager cannot know are -1 (AlertsBytes, Cursor, BacklogBytes,
// RetryQueued) and Version is empty.
type Status struct {
	Installed bool
	UnitPath  string
	Version   string
	Active    bool
	// ActiveState is systemd's word: active, activating, inactive, failed —
	// or unknown when systemd does not answer.
	ActiveState string
	Enabled     bool
	// Linger reports whether the service survives logout. A query that
	// fails reports false, which is the state install repairs.
	Linger bool
	// ConfigDir is the configured directory, reported even when missing.
	ConfigDir string
	// AlertsFile is empty when the configuration directory is missing.
	AlertsFile string
	// AlertsBytes is the alert file's size, Cursor the state file's offset,
	// and BacklogBytes what is read but not yet delivered; -1 when unknown.
	AlertsBytes  int64
	Cursor       int64
	BacklogBytes int64
	// RetryQueued counts the alerts waiting in the retry queues; -1 when
	// the state file cannot be read.
	RetryQueued int
	WebListen   string
	WebURL      string
	// Lines say the same in words, for the command output.
	Lines []string
}

// Status reports the service and its data without changing anything: no
// unit is written, no state-changing command runs, and a missing
// configuration directory is reported rather than created.
func (m *Manager) Status() (*Status, error) {
	st := &Status{
		UnitPath:     m.unitPath,
		ConfigDir:    m.configDir,
		AlertsBytes:  -1,
		Cursor:       -1,
		BacklogBytes: -1,
		RetryQueued:  -1,
	}
	if _, err := os.Lstat(m.unitPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("cannot look at %s: %v", m.unitPath, err)
		}
	} else {
		st.Installed = true
	}

	st.ActiveState = m.activeState()
	st.Active = st.ActiveState == "active"
	st.Enabled = m.isEnabled()
	st.Linger = m.lingerOn()
	st.Version, _ = m.programVersion()

	if fi, err := os.Stat(m.configDir); err != nil || !fi.IsDir() {
		st.Lines = append(st.Lines, "configuration directory: missing at "+m.configDir+" (alert install creates it)")
	} else {
		store, err := config.Open(config.Options{Dir: m.configDir})
		if err != nil {
			return nil, fmt.Errorf("configuration %s: %v", m.configDir, err)
		}
		// The same resolution the service itself sees under systemd: the
		// settings file and the program defaults, no shell environment.
		res := store.Current().Settings.Resolved(func(string) string { return "" })
		st.AlertsFile = res.AlertsFile
		st.WebListen = res.WebListen
		st.WebURL = webURL(res.WebListen)
		st.AlertsBytes = fileSize(res.AlertsFile)
		st.Cursor, st.RetryQueued = readState(res.StateFile)
		if st.AlertsBytes >= 0 && st.Cursor >= 0 {
			st.BacklogBytes = st.AlertsBytes - st.Cursor
			if st.BacklogBytes < 0 {
				st.BacklogBytes = 0
			}
		}
	}
	st.Lines = append(st.Lines, statusLines(st)...)
	return st, nil
}

// activeState is systemd's word for the service state, or unknown when it
// does not answer (no systemd, or no unit).
func (m *Manager) activeState() string {
	out, _ := m.systemctl("is-active", unitName)
	if s := strings.TrimSpace(out); s != "" {
		return s
	}
	return "unknown"
}

// isEnabled reports whether the unit starts at boot; any answer other than
// an enabled variant is no.
func (m *Manager) isEnabled() bool {
	out, _ := m.systemctl("is-enabled", unitName)
	return strings.HasPrefix(strings.TrimSpace(out), "enabled")
}

// lingerOn reports whether the user session stays around after logout; a
// query that fails counts as off, which is the state install repairs.
func (m *Manager) lingerOn() bool {
	out, err := m.runner.Run("loginctl", "show-user", userName(), "-p", "Linger", "--value")
	return err == nil && strings.TrimSpace(out) == "yes"
}

// statusLines turns the status into the lines the command prints.
func statusLines(st *Status) []string {
	var lines []string
	if !st.Installed {
		lines = append(lines, "service: not installed (no unit at "+st.UnitPath+")")
	} else {
		bits := []string{st.ActiveState}
		if st.Enabled {
			bits = append(bits, "enabled at boot")
		} else {
			bits = append(bits, "not enabled")
		}
		if st.Linger {
			bits = append(bits, "linger on")
		} else {
			bits = append(bits, "linger off")
		}
		lines = append(lines, "service: "+strings.Join(bits, ", "))
	}
	if st.Version != "" {
		lines = append(lines, "program: "+st.Version)
	}
	lines = append(lines, "configuration: "+st.ConfigDir)
	if st.AlertsFile == "" {
		return lines
	}
	var parts []string
	if st.AlertsBytes >= 0 {
		parts = append(parts, fmt.Sprintf("%d bytes", st.AlertsBytes))
	}
	if st.Cursor >= 0 {
		parts = append(parts, fmt.Sprintf("cursor at %d", st.Cursor))
	}
	if st.BacklogBytes > 0 {
		parts = append(parts, fmt.Sprintf("backlog %d bytes", st.BacklogBytes))
	}
	line := "alerts file: " + st.AlertsFile
	if len(parts) > 0 {
		line += " (" + strings.Join(parts, ", ") + ")"
	}
	lines = append(lines, line)
	if st.RetryQueued > 0 {
		lines = append(lines, fmt.Sprintf("retry queue: %d alert(s) waiting to be delivered", st.RetryQueued))
	}
	if st.WebURL != "" {
		lines = append(lines, "web: "+st.WebURL)
	}
	return lines
}

// fileSize is the size of path, or -1 when it cannot be stat'ed.
func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return -1
	}
	return fi.Size()
}

// dispatcherState is the part of the sender's state file that status reads:
// the cursor and the per-channel retry queues. Everything else in the file
// is ignored, so a state format that grows keeps working here.
type dispatcherState struct {
	Offset int64                        `json:"offset"`
	Retry  map[string][]json.RawMessage `json:"retry"`
}

// readState is the cursor offset and the number of alerts waiting in the
// retry queues; (-1, -1) when the file is missing or not readable as state.
func readState(path string) (int64, int) {
	data, err := os.ReadFile(path)
	if err != nil {
		return -1, -1
	}
	var st dispatcherState
	if json.Unmarshal(data, &st) != nil {
		return -1, -1
	}
	queued := 0
	for _, items := range st.Retry {
		queued += len(items)
	}
	return st.Offset, queued
}

// webURL is the address a browser on this machine opens for a loopback
// listen; an address without a host part counts as the loopback.
func webURL(listen string) string {
	host, rest := listen, ""
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		host, rest = listen[:i], listen[i:]
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + host + rest
}
