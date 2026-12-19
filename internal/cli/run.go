package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultRunKind = "command_failed"
	defaultTail    = 20
	tailMaxBytes   = 8 * 1024
)

// Forwarded to the child. From a terminal, Ctrl-C reaches the child directly as well (same
// process group), so it may see SIGINT twice; for cron and scripts it sees it once.
var forwarded = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}

// Run runs the command given on the command line with stdin/stdout/stderr passed
// through and exits with its status (128+N if killed by signal N). If it fails,
// cannot start or is killed, one alert is emitted with cmd, exit_code, signal,
// duration_ms and the output tail.
func Run(args []string, s Streams) int {
	s = s.withDefaults()
	var c common
	kind, tailN := defaultRunKind, defaultTail
	fs := newFlagSet("run")
	c.register(fs)
	fs.StringVar(&kind, "kind", kind, "")
	fs.IntVar(&tailN, "tail", tailN, "")
	var argv []string
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprint(s.Stdout, usage)
			return 0
		}
		// A bad alert flag must not stop the job: run what follows "--" with defaults.
		// Without "--" it is unknowable where the command starts, so nothing is run.
		warn(s.Stderr, "run: %v; using default alert settings (the command runs only if it follows --)", err)
		c, kind, tailN = common{}, defaultRunKind, defaultTail
		for i, a := range args {
			if a == "--" {
				argv = args[i+1:]
				break
			}
		}
	} else {
		argv = fs.Args()
	}
	if len(argv) == 0 {
		warn(s.Stderr, "run: missing <command>\n\n%s", usage)
		return 2
	}
	if kind == "" {
		kind = defaultRunKind
	}
	if c.src == "" && os.Getenv("ALERT_SRC") == "" {
		c.src = filepath.Base(argv[0])
	}

	// A reader that goes away (`alert run -- job | head -1`) must not kill alert before it
	// reports the job: with SIGPIPE caught, writes to stdout fail with EPIPE instead, and
	// passWriter ignores them. Notify rather than Ignore, so the child is not affected:
	// a caught signal is reset to its default on exec, an ignored one would be inherited.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	r := runCommand(argv, tailN, s)
	if r.code == 0 {
		return 0
	}
	w := c.writer()
	if !w.Emit(kind, r.fields(argv)...) || !w.Flush(flushTimeout) {
		warn(s.Stderr, "alert not written to %s", alertsFile(c.file))
	}
	return r.code
}

type result struct {
	code     int    // exit status alert itself returns
	signal   string // set if the child was killed by a signal
	startErr error  // set if the command could not be started
	duration time.Duration
	output   string // tail of combined stdout and stderr
}

// runCommand runs argv with stdio passed through, forwarding signals, and keeps the last
// tailN lines of output.
func runCommand(argv []string, tailN int, s Streams) result {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = s.Stdin
	var tail *tailBuffer
	if tailN > 0 {
		tail = &tailBuffer{lines: tailN, max: tailMaxBytes}
		cmd.Stdout = passWriter{s.Stdout, tail}
		cmd.Stderr = passWriter{s.Stderr, tail}
		// A background grandchild may hold the pipes open; do not wait for it after exit.
		cmd.WaitDelay = time.Second
	} else {
		cmd.Stdout, cmd.Stderr = s.Stdout, s.Stderr
	}

	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, forwarded...)
	defer signal.Stop(sigs)

	start := time.Now()
	if err := cmd.Start(); err != nil {
		code := 126 // as a shell does: 127 not found, 126 found but not runnable
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			code = 127
		}
		return result{code: code, startErr: err, duration: time.Since(start)}
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sg := <-sigs:
				_ = cmd.Process.Signal(sg)
			case <-done:
				return
			}
		}
	}()
	_ = cmd.Wait() // the status is read from ProcessState; ErrWaitDelay is not a failure
	close(done)

	r := result{duration: time.Since(start)}
	if tail != nil {
		r.output = tail.String()
	}
	st := cmd.ProcessState
	if st == nil {
		r.code = 1
		return r
	}
	switch ws, ok := st.Sys().(syscall.WaitStatus); {
	case ok && ws.Signaled():
		r.code = 128 + int(ws.Signal())
		r.signal = signalName(ws.Signal())
	default:
		r.code = st.ExitCode()
	}
	return r
}

func (r result) fields(argv []string) []any {
	cmdline := quoteArgs(argv)
	name := filepath.Base(argv[0])
	var msg string
	switch {
	case r.startErr != nil:
		msg = fmt.Sprintf("%s could not start: %v", name, r.startErr)
	case r.signal != "":
		msg = fmt.Sprintf("%s killed by %s", name, r.signal)
	default:
		msg = fmt.Sprintf("%s failed with exit code %d", name, r.code)
	}
	kv := []any{"msg", msg, "cmd", cmdline, "exit_code", r.code}
	if r.signal != "" {
		kv = append(kv, "signal", r.signal)
	}
	if r.startErr != nil {
		kv = append(kv, "error", r.startErr.Error())
	}
	kv = append(kv, "duration_ms", r.duration.Milliseconds())
	if r.output != "" {
		kv = append(kv, "output", r.output)
	}
	return kv
}

// passWriter copies output to the terminal and the tail. It never fails, so a closed
// stdout cannot stop the copy and leave the child blocked on a full pipe.
type passWriter struct {
	out  io.Writer
	tail *tailBuffer
}

func (p passWriter) Write(b []byte) (int, error) {
	_, _ = p.out.Write(b)
	_, _ = p.tail.Write(b)
	return len(b), nil
}

// tailBuffer keeps the last max bytes written; String returns at most the last lines lines.
// stdout and stderr are separate pipes, so their relative order is only approximate.
type tailBuffer struct {
	lines, max int

	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return len(p), nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		t.buf = t.buf[over:]
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	sg := strings.ToValidUTF8(string(t.buf), "�")
	t.mu.Unlock()
	ls := strings.Split(strings.TrimRight(sg, "\n"), "\n")
	if len(ls) > t.lines {
		ls = ls[len(ls)-t.lines:]
	}
	return strings.Join(ls, "\n")
}

// quoteArgs joins argv as a shell would need it typed.
func quoteArgs(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-") == "" {
			q[i] = a
		} else {
			q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(q, " ")
}

var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP: "SIGHUP", syscall.SIGINT: "SIGINT", syscall.SIGQUIT: "SIGQUIT",
	syscall.SIGILL: "SIGILL", syscall.SIGTRAP: "SIGTRAP", syscall.SIGABRT: "SIGABRT",
	syscall.SIGBUS: "SIGBUS", syscall.SIGFPE: "SIGFPE", syscall.SIGKILL: "SIGKILL",
	syscall.SIGSEGV: "SIGSEGV", syscall.SIGPIPE: "SIGPIPE", syscall.SIGALRM: "SIGALRM",
	syscall.SIGTERM: "SIGTERM",
}

func signalName(sg syscall.Signal) string {
	if n, ok := signalNames[sg]; ok {
		return n
	}
	return fmt.Sprintf("signal %d", int(sg))
}
