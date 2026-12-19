package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"standeside-alert/trigger/go/alertwriter"
)

// Emit appends one alert from command-line arguments. It never breaks the
// caller: it exits 0 whatever happens (warnings go to Stderr) unless --strict
// is given, and it never waits longer than flushTimeout for the file.
func Emit(args []string, s Streams) int {
	s = s.withDefaults()
	strict := hasFlag(args, "strict")
	bad := func(format string, a ...any) int {
		warn(s.Stderr, format, a...)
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
			fmt.Fprint(s.Stdout, usage)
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
			warn(s.Stderr, "emit: %s", p)
		}
		if strict {
			return 2
		}
	}

	w := c.writer()
	if !send(w) || !w.Flush(flushTimeout) {
		warn(s.Stderr, "alert not written to %s", alertsFile(c.file))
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
