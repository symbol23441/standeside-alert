// Package service manages the Linux systemd user service of the alert
// program: install (directories, permissions, the unit, boot start-up, the
// first start and the self-check), start, stop, restart, status and
// uninstall.
//
// The manager writes no file and runs no command outside two seams a test
// controls. The Runner runs every system command — systemctl, loginctl, the
// privileged install -d for the alert directory, the program's --version —
// and Options.Home pins where the unit is written, so a test simulates a
// whole Linux host inside a temporary directory and changes nothing on the
// machine. Without an injected Runner the commands are real, and a host
// without Linux refuses them: on macOS the alert program runs in the
// foreground instead.
//
// The unit follows one convention, shared with the unified entry this
// package is called from: ExecStart is the absolute program path, then the
// serve subcommand, then --config-dir and the absolute configuration
// directory — nothing else, so the service reads the same directory a
// manual run reads. The alert file, the cursor, the retry queue and the
// configuration stay in place through everything this package does;
// uninstall removes only the unit.
//
// The next release wave wires Install, Start, Stop, Restart, Status and
// Uninstall into the alert subcommands of the same name.
package service

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// unitName is the systemd user unit the manager owns.
const unitName = "alert.service"

// Options tells New what to manage. Program and ConfigDir are the two paths
// a caller passes; everything else has a default a test can pin.
type Options struct {
	// Program is the alert program the unit starts, for example the alert
	// binary. Empty means the current executable. It is kept absolute:
	// ExecStart needs an absolute path.
	Program string
	// ConfigDir is the configuration directory the service reads. Empty
	// means the ALERT_CONFIG_DIR environment variable, then config/ next to
	// the program — the same priority config.Open applies.
	ConfigDir string
	// Home is the user's home directory; the unit is written under it
	// (or under XDG_CONFIG_HOME when set). Defaults to os.UserHomeDir;
	// tests pin a temporary directory.
	Home string
	// Runner runs one system command and returns its standard output.
	// Nil means real commands, which need Linux with systemd.
	Runner Runner
	// Getenv reads an environment variable. Nil means os.Getenv; tests pin
	// an empty one so the machine's environment cannot leak in.
	Getenv func(string) string
	// Dial checks that the web answers on its listen address. Nil means a
	// TCP connect. Not answering is a warning, never a stop: delivery
	// continues without the web.
	Dial func(addr string) error
	// Sleep waits between the self-check's attempts. Nil means time.Sleep.
	Sleep func(time.Duration)
}

// Manager manages the systemd user service for one program and one
// configuration directory. Create one with New and call its methods; they
// are not meant for concurrent use.
type Manager struct {
	program   string
	configDir string
	unitDir   string
	unitPath  string
	runner    Runner
	dial      func(addr string) error
	sleep     func(time.Duration)
}

// New resolves the paths the manager works on. Program and ConfigDir are
// made absolute, the unit path is derived from the home directory, and the
// seams get their defaults.
func New(opts Options) (*Manager, error) {
	program := opts.Program
	if program == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("no program: pass Options.Program (the alert executable) or run from a locatable executable: %v", err)
		}
		program = exe
	}
	program, err := filepath.Abs(program)
	if err != nil {
		return nil, fmt.Errorf("program %s: %v", opts.Program, err)
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	configDir := opts.ConfigDir
	if configDir == "" {
		configDir = getenv("ALERT_CONFIG_DIR")
	}
	if configDir == "" {
		// The same last resort config.Open applies: config/ next to the
		// program.
		configDir = filepath.Join(filepath.Dir(program), "config")
	}
	configDir, err = filepath.Abs(configDir)
	if err != nil {
		return nil, fmt.Errorf("config directory %s: %v", opts.ConfigDir, err)
	}
	home := opts.Home
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("no home directory: pass Options.Home: %v", err)
		}
	}
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
		unitDir = filepath.Join(xdg, "systemd", "user")
	}
	runner := opts.Runner
	if runner == nil {
		runner = systemRunner{}
	}
	dial := opts.Dial
	if dial == nil {
		dial = dialTCP
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	return &Manager{
		program:   program,
		configDir: configDir,
		unitDir:   unitDir,
		unitPath:  filepath.Join(unitDir, unitName),
		runner:    runner,
		dial:      dial,
		sleep:     sleep,
	}, nil
}

// Program is the absolute path of the program the unit starts.
func (m *Manager) Program() string { return m.program }

// ConfigDir is the absolute configuration directory the service reads.
func (m *Manager) ConfigDir() string { return m.configDir }

// UnitPath is the systemd user unit file the manager owns.
func (m *Manager) UnitPath() string { return m.unitPath }

// Runner runs one system command and returns its standard output. The
// manager routes every systemctl, loginctl and privileged install command
// through it, and asks the program its version with it. Tests inject a
// runner that records commands instead of running them.
type Runner interface {
	Run(name string, args ...string) (stdout string, err error)
}

// systemRunner is the real Runner. It refuses on a non-Linux host before
// anything runs: every command it would run assumes systemd.
type systemRunner struct{}

func (systemRunner) Run(name string, args ...string) (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("%s needs Linux with systemd; on macOS run the alert program in the foreground instead", name)
	}
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	msg := fmt.Sprintf("%s %s: %v", name, strings.Join(args, " "), err)
	if s := strings.TrimSpace(stderr.String()); s != "" {
		if len(s) > 400 {
			s = s[len(s)-400:]
		}
		msg += ": " + s
	}
	return stdout.String(), errors.New(msg)
}

// systemctl runs one systemctl --user command.
func (m *Manager) systemctl(args ...string) (string, error) {
	return m.runner.Run("systemctl", append([]string{"--user"}, args...)...)
}

// privileged runs one command as root: directly when this process already
// is root, otherwise through passwordless sudo, which fails fast when it
// would want a password. The error then says the exact command to run by
// hand once, after which the caller can run the same command again.
func (m *Manager) privileged(name string, args ...string) (string, error) {
	if os.Geteuid() == 0 {
		return m.runner.Run(name, args...)
	}
	out, err := m.runner.Run("sudo", append([]string{"-n", name}, args...)...)
	if err != nil {
		return out, fmt.Errorf("%v\n    run this once by hand, then run the command again: sudo %s %s", err, name, strings.Join(args, " "))
	}
	return out, nil
}

// userName is the account the service runs as: this one.
func userName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	return strconv.Itoa(os.Geteuid())
}

// userGroup is this user's primary group, by id when the name is unknown.
func userGroup() string {
	if u, err := user.Current(); err == nil && u.Gid != "" {
		return u.Gid
	}
	return strconv.Itoa(os.Getegid())
}

// dialTCP is the default web probe: a plain TCP connect that sends nothing,
// so the self-check never touches a channel.
func dialTCP(addr string) error {
	c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return err
	}
	return c.Close()
}
