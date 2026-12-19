// entry_web.go is `alert web`, the standalone configuration mode (ADR 0009):
// it edits the configuration through the store-backed page and starts no
// sender — the standalone web never consumes alerts. Local mode serves this
// machine's configuration on the loopback; remote mode forwards the web of a
// user@host over ssh through internal/cli, which owns the ports, the browser
// and the cleanup of both modes.
package main

import (
	"os"
	"strings"

	"standeside-alert/internal/cli"
	conf "standeside-alert/internal/config"
)

// webSignals, when set, is where the standalone web's stop signal comes from
// (tests inject it; by default cli.Web watches SIGINT and SIGTERM itself).
var webSignals <-chan os.Signal

// entryWeb dispatches alert web.
func entryWeb(args []string, s cli.Streams) int {
	dir, target, rest := webTarget(args)
	if target != "" {
		if dir != "" {
			warn(s.Stderr, "web: --config-dir names a directory on this machine; the remote target %s edits the configuration of that host", target)
			return 2
		}
		// Remote mode: the arguments reach cli.Web as they are, so its own
		// flag and target rules decide.
		return cli.Web(args, s, cli.WebExtras{})
	}
	store, err := conf.Open(conf.Options{Dir: dir})
	if err != nil {
		// The store leaves the files exactly as they are on an invalid set.
		warn(s.Stderr, "%v\nthe files are unchanged; fix the configuration and start again", err)
		return 1
	}
	// Local mode: the real page, on the store, loopback only. cli.Web
	// reports a taken port and exits without opening the browser — a wrong
	// port must not land on someone else's service.
	return cli.Web(rest, s, cli.WebExtras{Handler: NewRuntimeHandler(store, nil), Signals: webSignals})
}

// webTarget splits web arguments into the --config-dir value, the optional
// [user@host] target (the first argument that is not a flag and not a
// flag's value), and the remaining arguments. It accepts both the
// --config-dir DIR and the --config-dir=DIR spellings, single or double
// dash, so the flag can sit anywhere. The port flags of cli.Web consume the
// word after them, so a port is never mistaken for the target; anything
// cli.Web does not accept is its own error to report.
func webTarget(args []string) (dir, target string, rest []string) {
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case (a == "--config-dir" || a == "-config-dir") && i+1 < len(args):
			dir = args[i+1]
			i++
		case strings.HasPrefix(a, "--config-dir="):
			dir = strings.TrimPrefix(a, "--config-dir=")
		case strings.HasPrefix(a, "-config-dir="):
			dir = strings.TrimPrefix(a, "-config-dir=")
		case (a == "--port" || a == "-port" || a == "--remote-port" || a == "-remote-port" ||
			a == "--ssh-port" || a == "-ssh-port") && i+1 < len(args):
			i++ // the flag's value, kept in rest untouched
			rest = append(rest, args[i-1], args[i])
		default:
			rest = append(rest, a)
			if target == "" && !strings.HasPrefix(a, "-") {
				target = a
			}
		}
	}
	return dir, target, rest
}
