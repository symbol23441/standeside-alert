// alert appends alerts to ALERTS_FILE from any language or script.
//
//	alert emit [flags] <kind> [key=value ...] [key:=<JSON value> ...]
//	alert emit [flags] --json '<one JSON object>'
//	alert run [flags] [--] <command> [args ...]
//
// emit never breaks the caller: it exits 0 whatever happens (warnings go to stderr) unless
// --strict is given, and it never waits longer than flushTimeout for the file.
// run passes the command's exit status through and emits one alert if the command fails.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"standeside-alert/trigger/go/alertwriter"
)

// version is set at build time: -ldflags "-X main.version=..."
var version = "dev"

// flushTimeout bounds how long alert waits for the alert to reach the file.
const flushTimeout = 2 * time.Second

const usage = `usage:
  alert emit [flags] <kind> [key=value ...] [key:=<JSON value> ...]
  alert emit [flags] --json '<one JSON object>'
  alert run [flags] [--] <command> [args ...]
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

common flags (before <kind> / <command>):
  --src S       src field (default $ALERT_SRC, else "alert"; for run the command name)
  --host H      host field (default $ALERT_HOST, else the host name)
  --file PATH   alert file (default $ALERTS_FILE, else /var/log/alerts/alerts.ndjson)
emit flags:
  --strict      exit 2 on invalid input and 1 if the alert was not written
run flags:
  --kind K      alert kind (default command_failed)
  --tail N      output lines kept for the alert (default 20, 0 = none, at most 8 KB)
`

func main() {
	os.Exit(realMain(os.Args[1:]))
}

func realMain(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "emit":
		return cmdEmit(args[1:])
	case "run":
		return cmdRun(args[1:])
	case "--version", "-version", "version":
		fmt.Printf("alert %s (alertwriter %s)\n", version, alertwriter.Version)
		return 0
	case "help", "--help", "-help", "-h":
		fmt.Print(usage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "alert: unknown command %q\n\n%s", args[0], usage)
	return 2
}

func warn(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "alert: "+format+"\n", a...)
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

// ------------------------------------------------------------------ emit

func cmdEmit(args []string) int {
	strict := hasFlag(args, "strict")
	bad := func(format string, a ...any) int {
		warn(format, a...)
		if strict {
			return 2
		}
		return 0
	}

	var c common
	var rawJSON string
	fs := newFlagSet("emit")
	c.register(fs)
	fs.String("json", "", "")
	fs.Bool("strict", false, "")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Print(usage)
			return 0
		}
		return bad("emit: %v; alert dropped", err)
	}
	jsonSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "json" {
			jsonSet, rawJSON = true, f.Value.String()
		}
	})
	if c.src == "" && os.Getenv("ALERT_SRC") == "" {
		c.src = "alert"
	}

	var problems []string
	var send func(w *alertwriter.Writer) bool
	if jsonSet {
		if fs.NArg() > 0 {
			problems = append(problems, fmt.Sprintf("--json takes no other arguments; ignored %q", fs.Args()))
		}
		line, err := compactObject(rawJSON)
		if err != nil {
			// Keep the alert rather than lose it: send the text wrapped in a valid record.
			problems = append(problems, fmt.Sprintf("--json: %v; sent as kind alert_invalid_json", err))
			send = func(w *alertwriter.Writer) bool {
				return w.Emit("alert_invalid_json", "raw", rawJSON, "error", err.Error())
			}
		} else {
			send = func(w *alertwriter.Writer) bool { return w.EmitRaw(line) }
		}
	} else {
		kind, kv, ps := parseEmitArgs(fs.Args())
		problems = append(problems, ps...)
		send = func(w *alertwriter.Writer) bool { return w.Emit(kind, kv...) }
	}
	if len(problems) > 0 {
		for _, p := range problems {
			warn("emit: %s", p)
		}
		if strict {
			return 2
		}
	}

	w := c.writer()
	if !send(w) || !w.Flush(flushTimeout) {
		warn("alert not written to %s", alertsFile(c.file))
		if strict {
			return 1
		}
	}
	return 0
}

// parseEmitArgs turns "<kind> k=v k:=json ..." into a kind and field pairs. Problems are
// reported but never stop the alert: a missing kind becomes "unknown", invalid raw JSON is
// kept as a string, arguments without '=' go to "_args".
func parseEmitArgs(args []string) (kind string, kv []any, problems []string) {
	if len(args) == 0 || strings.Contains(args[0], "=") || args[0] == "" {
		problems = append(problems, "missing <kind>; using \"unknown\"")
		kind = "unknown"
	} else {
		kind, args = args[0], args[1:]
	}
	var extra []any
	for _, a := range args {
		i := strings.IndexByte(a, '=')
		if i <= 0 || (i == 1 && a[0] == ':') {
			problems = append(problems, fmt.Sprintf("%q is not key=value or key:=json; kept under _args", a))
			extra = append(extra, a)
			continue
		}
		key, val := a[:i], a[i+1:]
		if strings.HasSuffix(key, ":") {
			key = key[:len(key)-1]
			if json.Valid([]byte(val)) {
				kv = append(kv, key, json.RawMessage(val))
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: invalid JSON %q; kept as a string", key, val))
		}
		kv = append(kv, key, val)
	}
	if extra != nil {
		kv = append(kv, "_args", extra)
	}
	return kind, kv, problems
}

// compactObject checks that s is exactly one JSON object and returns it on one line.
func compactObject(s string) (string, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return "", fmt.Errorf("not valid JSON: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", fmt.Errorf("trailing data after the JSON object")
	}
	if raw[0] != '{' {
		return "", fmt.Errorf("not a JSON object")
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// hasFlag reports whether -name or --name appears among the leading flags. It runs before
// flag parsing so that --strict also applies to flag errors.
func hasFlag(args []string, name string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || !strings.HasPrefix(a, "-") {
			return false
		}
		f := strings.TrimLeft(a, "-")
		switch f {
		case name, name + "=true":
			return true
		case "src", "host", "file", "json", "kind", "tail":
			i++ // skip the flag's value
		}
	}
	return false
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
