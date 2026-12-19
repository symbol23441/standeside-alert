// entry_service.go is `alert install / start / stop / restart / status /
// uninstall`: the Linux systemd user service of the formal mode, through
// internal/service. The manager runs on two seams — the command runner and
// the home directory — so tests simulate a whole host without touching the
// machine; on a host without systemd every command refuses with the message
// that says to run the foreground instead.
package main

import (
	"fmt"
	"os"

	"standeside-alert/internal/cli"
	"standeside-alert/internal/service"
)

// newServiceManager builds the manager the service subcommands use. The
// program is this executable; the configuration directory follows the normal
// priority (the --config-dir flag, ALERT_CONFIG_DIR, config/ next to the
// program). Tests replace the variable with a manager whose commands run
// against a fake systemd.
var newServiceManager = func(dir string) (*service.Manager, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("no program: pass --config-dir or run from a locatable executable: %v", err)
	}
	return service.New(service.Options{Program: exe, ConfigDir: dir, Getenv: os.Getenv})
}

// serviceCommand runs one service subcommand and prints what it did.
func serviceCommand(name string, args []string, s cli.Streams) int {
	s = withDefaults(s)
	dir := ""
	fs := newFlagSet(name)
	fs.StringVar(&dir, "config-dir", "", "")
	if err := fs.Parse(args); err != nil {
		warn(s.Stderr, "%s: %v\n\n%s", name, err, alertUsage)
		return 2
	}
	if fs.NArg() > 0 {
		warn(s.Stderr, "%s: unexpected argument %q\n\n%s", name, fs.Arg(0), alertUsage)
		return 2
	}
	m, err := newServiceManager(dir)
	if err != nil {
		warn(s.Stderr, "%s: %v", name, err)
		return 1
	}
	switch name {
	case "install":
		rep, err := m.Install()
		return reportService(name, rep, err, s)
	case "start":
		if err := m.Start(); err != nil {
			warn(s.Stderr, "start: %v", err)
			return 1
		}
		fmt.Fprintln(s.Stdout, "started "+serviceUnit(m))
		return 0
	case "stop":
		if err := m.Stop(); err != nil {
			warn(s.Stderr, "stop: %v", err)
			return 1
		}
		fmt.Fprintln(s.Stdout, "stopped "+serviceUnit(m))
		return 0
	case "restart":
		if err := m.Restart(); err != nil {
			warn(s.Stderr, "restart: %v", err)
			return 1
		}
		fmt.Fprintln(s.Stdout, "restarted "+serviceUnit(m))
		return 0
	case "status":
		st, err := m.Status()
		if err != nil {
			warn(s.Stderr, "status: %v", err)
			return 1
		}
		for _, ln := range st.Lines {
			fmt.Fprintln(s.Stdout, ln)
		}
		return 0
	case "uninstall":
		rep, err := m.Uninstall()
		return reportService(name, rep, err, s)
	}
	// Unreachable: entryMain only passes the six names above.
	warn(s.Stderr, "unknown service command %q", name)
	return 2
}

// reportService prints an install or uninstall report: the steps on stdout,
// the warnings on stderr, and a non-zero exit when the command failed.
func reportService(name string, rep *service.Report, err error, s cli.Streams) int {
	if err != nil {
		warn(s.Stderr, "%s: %v", name, err)
		return 1
	}
	for _, ln := range rep.Lines {
		fmt.Fprintln(s.Stdout, ln)
	}
	for _, w := range rep.Warnings {
		warn(s.Stderr, "%s", w)
	}
	if rep.NextStep != "" {
		fmt.Fprintln(s.Stdout, rep.NextStep)
	}
	return 0
}

// serviceUnit is how the messages name the managed unit.
func serviceUnit(m *service.Manager) string {
	if p := m.UnitPath(); p != "" {
		return "alert.service (" + p + ")"
	}
	return "alert.service"
}
