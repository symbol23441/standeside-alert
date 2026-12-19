// alert appends alerts to ALERTS_FILE from any language or script, and serves
// or forwards the web UI.
//
//	alert emit [flags] <kind> [key=value ...] [key:=<JSON value> ...]
//	alert emit [flags] --json '<one JSON object>'
//	alert run [flags] [--] <command> [args ...]
//	alert send [flags] [text ... | '<one JSON object>']   (stdin when no arguments)
//	alert web [flags] [user@host]
//
// emit never breaks the caller: it exits 0 whatever happens (warnings go to stderr) unless
// --strict is given, and it never waits longer than flushTimeout for the file.
// run passes the command's exit status through and emits one alert if the command fails.
// send wraps plain text as an object with ts and message; a single JSON object is kept
// as it is; with no arguments stdin is read.
// web serves the web UI on the loopback interface, or forwards the web of user@host over
// SSH, opens the browser and closes the tunnel on exit.
//
// The command implementations live in internal/cli, so the unified entry of the next
// release wave can call them; this binary only wires the process streams.
package main

import (
	"os"

	"standeside-alert/internal/cli"
)

// version is set at build time: -ldflags "-X main.version=..."
var version = "dev"

func main() {
	os.Exit(cli.Main(os.Args[1:], cli.Options{
		Version: version,
		Streams: cli.Streams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr},
	}))
}
