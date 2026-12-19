// Package cli holds the alert command-line surface: emit, run, send and web.
//
// The write tools (emit, run, send) append alerts to the alert file and never
// fail the caller: they exit 0 whatever happens (warnings on stderr) unless
// --strict is given. web serves the web UI on the loopback interface, or
// forwards the web of a remote host over SSH and opens the local browser.
//
// The next release wave builds the unified alert entry on these exported
// functions; cmd/alert wires them into the standalone alert binary meanwhile.
package cli

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"standeside-alert/trigger/go/alertwriter"
)

// version of the command set, reported by --version when Options.Version is empty.
const defaultVersion = "dev"

// flushTimeout bounds how long the write tools wait for the alert to reach the file.
const flushTimeout = 2 * time.Second

// Streams are the process streams a command reads from and writes to. Nil
// fields behave as empty stdin and discarded stdout/stderr.
type Streams struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// withDefaults replaces nil streams so no command has to nil-check them.
func (s Streams) withDefaults() Streams {
	if s.Stdin == nil {
		s.Stdin = strings.NewReader("")
	}
	if s.Stdout == nil {
		s.Stdout = io.Discard
	}
	if s.Stderr == nil {
		s.Stderr = io.Discard
	}
	return s
}

// WebExtras carries the web-only knobs. All fields are optional; the defaults
// are a placeholder page, the platform browser opener and the ssh on PATH.
type WebExtras struct {
	// Handler serves the web UI in local mode. nil serves a placeholder page
	// until the web UI ships with the unified entry.
	Handler http.Handler
	// OpenBrowser opens the given URL. Defaults to the platform opener
	// (open on macOS, xdg-open elsewhere). Failures warn but never stop web.
	OpenBrowser func(url string) error
	// SSHBinary is the ssh program used for remote forwarding. Default "ssh".
	// Tests inject a fake ssh process here.
	SSHBinary string
	// Signals, when set, is the channel web waits on for the stop signal;
	// the caller then owns signal.Notify. Default: web watches SIGINT and
	// SIGTERM itself.
	Signals <-chan os.Signal
}

// Options configures Main.
type Options struct {
	// Version is reported by --version. Default "dev".
	Version string
	Streams
	WebExtras
}

// usage is the whole command surface. The emit and run sections describe
// behaviour that predates this package and must not change.
const usage = `usage:
  alert emit [flags] <kind> [key=value ...] [key:=<JSON value> ...]
  alert emit [flags] --json '<one JSON object>'
  alert run [flags] [--] <command> [args ...]
  alert send [flags] [text ... | '<one JSON object>']
  alert web [flags] [user@host]
  alert --version | help

emit appends one alert line: ts, src, kind, host, pid, then the fields.
  key=value       string field
  key:=<JSON>     raw JSON field: number, true/false, null, object, array
  arguments without '=' are kept under "_args"
  --json '<obj>'  append this JSON object as it is (compacted to one line)
  Exits 0 even if the alert cannot be written (warning on stderr).

run runs the command with stdin/stdout/stderr passed through and exits with its
status (128+N if killed by signal N). If it fails, cannot start or is killed,
one alert is emitted with cmd, exit_code, signal, duration_ms and the output tail.

send appends one alert per input. Plain text is wrapped as an object with ts and
message; exactly one JSON object is appended as it is (compacted to one line),
keeping its business fields. With no arguments, stdin is read: one JSON object,
or one alert per non-empty line (a line that is an object stays structured).
  --kind K      kind for text alerts (default "message")
  Exits 0 even if the alert cannot be written (warning on stderr).

web serves the web UI on the loopback interface (127.0.0.1) only.
  alert web              local mode: serve the web UI of this machine
  alert web user@host    remote mode: forward the web running on user@host
                         through ssh, open the browser, close the tunnel on exit
  --port N        local port (default 8099, 0 = a free port in local mode)
  --remote-port N the port the web listens on, on the remote host (default 8099)
  --ssh-port N    port for ssh to connect to (default: the local ssh config,
                  usually 22)
  When the local port is already taken, web reports it and exits without
  opening the browser; use --port to pick another one.

common flags (before <kind> / <command> / text / target):
  --src S       src field (default $ALERT_SRC, else "alert"; for run the command name)
  --host H      host field (default $ALERT_HOST, else the host name)
  --file PATH   alert file (default $ALERTS_FILE, else /var/log/alerts/alerts.ndjson)
emit/send flags:
  --strict      exit 2 on invalid input and 1 if the alert was not written
run flags:
  --kind K      alert kind (default command_failed)
  --tail N      output lines kept for the alert (default 20, 0 = none, at most 8 KB)
`

// Main runs one command. It is the dispatch of the standalone alert binary;
// the unified entry calls Emit, Run, Send and Web directly instead.
func Main(args []string, o Options) int {
	o = o.withDefaults()
	if len(args) == 0 {
		fmt.Fprint(o.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "emit":
		return Emit(args[1:], o.Streams)
	case "run":
		return Run(args[1:], o.Streams)
	case "send":
		return Send(args[1:], o.Streams)
	case "web":
		return Web(args[1:], o.Streams, o.WebExtras)
	case "--version", "-version", "version":
		fmt.Fprintf(o.Stdout, "alert %s (alertwriter %s)\n", o.Version, alertwriter.Version)
		return 0
	case "help", "--help", "-help", "-h":
		fmt.Fprint(o.Stdout, usage)
		return 0
	}
	fmt.Fprintf(o.Stderr, "alert: unknown command %q\n\n%s", args[0], usage)
	return 2
}

// withDefaults fills the version so Main never sees an empty one.
func (o Options) withDefaults() Options {
	o.Streams = o.Streams.withDefaults()
	if o.Version == "" {
		o.Version = defaultVersion
	}
	return o
}

func warn(w io.Writer, format string, a ...any) {
	fmt.Fprintf(w, "alert: "+format+"\n", a...)
}

type common struct {
	src, host, file string
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.src, "src", "", "")
	fs.StringVar(&c.host, "host", "", "")
	fs.StringVar(&c.file, "file", "", "")
}

func (c *common) writer() *alertwriter.Writer {
	return alertwriter.New(alertwriter.Options{Path: c.file, Src: c.src, Host: c.host, QueueSize: 16})
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

func alertsFile(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := os.Getenv("ALERTS_FILE"); v != "" {
		return v
	}
	return alertwriter.DefaultPath
}
