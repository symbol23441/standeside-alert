// entry.go is the unified alert entry: one binary, published under the
// program name alert, carries the whole surface of spec.md —
//
//	alert                    the local foreground experience: sender and web on
//	                         config/ and data/ next to the program, no sudo
//	alert serve              the formal mode the systemd unit runs
//	alert emit / run / send  the write commands of internal/cli
//	alert web [user@host]    the standalone configuration web, or an ssh
//	                         forwarding to a remote one
//	alert install / start / stop / restart / status / uninstall
//	                         the systemd user service (internal/service)
//	alert --version / help
//
// Directory priority everywhere is --config-dir, then ALERT_CONFIG_DIR, then
// config/ next to the executable. The write commands keep their own paths
// (--file, ALERTS_FILE, else the formal default): they are separate from the
// sender on purpose (ADR 0009), and a stopped service never breaks a writer.
//
// Built as alert-dispatch the binary instead behaves exactly like before
// (legacyMain): a bare run is one dispatch round. The internal helpers
// --test, --preview, --replay and --web stay reachable under both names.
package main

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"standeside-alert/internal/cli"
	"standeside-alert/trigger/go/alertwriter"
)

// alertUsage is the help text of the unified entry.
const alertUsage = `usage:
  alert               local foreground: the sender and the web on this machine,
                      using config/ and data/ next to the program, no sudo
  alert serve [flags] the formal mode the systemd service runs (alert serve)
  alert emit [flags] <kind> [key=value ...] [key:=<JSON value> ...]
  alert emit [flags] --json '<one JSON object>'
  alert run [flags] [--] <command> [args ...]
  alert send [flags] [text ... | '<one JSON object>']   (stdin when no arguments)
  alert web [flags] [user@host]
                      local: edit this machine's configuration in the browser
                      user@host: forward the remote web over ssh and open it
  alert install | start | stop | restart | status | uninstall
                      manage the systemd user service (Linux; install also
                      enables boot start and runs the self-check)
  alert --version | help

serve and the bare run (foreground flags):
  --config-dir DIR    the configuration directory (else $ALERT_CONFIG_DIR,
                      else config/ next to the program)
  --web on|off        the web page of the foreground; default from
                      settings.json "web", else on. The web always listens on
                      a loopback address only (web_listen, default
                      127.0.0.1:8099) and never needs a login. A taken port is
                      reported and the sender keeps delivering.

emit/run/send append alerts and never fail the caller (warnings on stderr,
exit 0 unless --strict). See "alert emit --help" and "alert run --help" for
their flags. web flags: --port, --remote-port, --ssh-port.

internal helper commands kept from the dispatcher:
  --test [text]       send one test message through the configured channels
  --preview [json]    print one alert's post-processing, send nothing
  --replay [file]     simulate aggregation over NDJSON, send nothing
  --web [addr]        the dispatcher's own configuration page (env-file based;
                      the standalone web above is the one to use)
`

// entryMain runs one alert command. argv[0] is the program name the binary
// was invoked under.
func entryMain(argv []string, s cli.Streams) int {
	if len(argv) == 0 {
		return 2
	}
	if legacyName(argv[0]) {
		return legacyMain(argv)
	}
	s = withDefaults(s)
	args := argv[1:]
	if len(args) == 0 {
		return localCommand(nil, s)
	}
	switch args[0] {
	case "--version", "-version", "version":
		fmt.Fprintf(s.Stdout, "alert %s (alertwriter %s)\n", version, alertwriter.Version)
		return 0
	case "help", "--help", "-help", "-h":
		fmt.Fprint(s.Stdout, alertUsage)
		return 0
	case "emit":
		return cli.Emit(args[1:], s)
	case "run":
		return cli.Run(args[1:], s)
	case "send":
		return cli.Send(localSendArgs(args[1:]), s)
	case "web":
		return entryWeb(args[1:], s)
	case "serve":
		return serveCommand(args[1:], s)
	case "install", "start", "stop", "restart", "status", "uninstall":
		return serviceCommand(args[0], args[1:], s)
	case "--test":
		applyConfigDir(false, configRulesKey, configAggsKey)
		loadConfig()
		return sendTest(strings.Join(args[1:], " "))
	case "--preview":
		applyConfigDir(false, configRulesKey, configAggsKey)
		loadConfig()
		return preview(strings.Join(args[1:], " "), s.Stdin, s.Stdout, s.Stderr)
	case "--replay":
		applyConfigDir(false, configRulesKey, configAggsKey)
		loadConfig()
		return replayMain(args[1:])
	case "--web":
		return legacyWebCommand(args[1:], s)
	default:
		// Unknown flags belong to the bare foreground run, so `alert
		// --config-dir X` works and a misspelled flag is reported by the
		// flag parser instead of being taken for a subcommand.
		if strings.HasPrefix(args[0], "-") {
			return localCommand(args, s)
		}
		fmt.Fprintf(s.Stderr, "alert: unknown command %q\n\n%s", args[0], alertUsage)
		return 2
	}
}

// withDefaults fills nil streams so no command has to nil-check them — the
// same contract cli.Streams.withDefaults (unexported there) gives the write
// commands.
func withDefaults(s cli.Streams) cli.Streams {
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

// newFlagSet is a quiet flag set: parse errors come back, --help is a
// normal return, and nothing prints by itself — the caller formats every
// message around the usage text.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// warn prints one "alert: ..." line to a stream, the way cli.warn does for
// the write commands.
func warn(w io.Writer, format string, a ...any) {
	fmt.Fprintf(w, "alert: "+format+"\n", a...)
}

// legacyName reports whether argv0 is the dispatcher binary name, whose
// surface must not change.
func legacyName(argv0 string) bool {
	return strings.TrimSuffix(filepath.Base(argv0), ".exe") == "alert-dispatch"
}

// legacyWebCommand is the --web helper: the dispatcher's env-file based
// configuration page, kept for the alert-dispatch scripts. A rules file that
// cannot be read is a startup error, the same as in legacyMain.
func legacyWebCommand(args []string, s cli.Streams) int {
	applyConfigDir(false, configEnvKey)
	if err := applyWebEnvFile(); err != nil {
		warn(s.Stderr, "--web: %v", err)
		return 1
	}
	applyConfigDir(true, configRulesKey, configAggsKey)
	// The env file may have supplied the variables loadConfig already read.
	loadConfig()
	addr := ""
	if len(args) > 0 {
		addr = args[0]
	}
	return serveWeb(webListen(addr))
}
