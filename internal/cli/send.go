package cli

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// defaultSendKind is the kind of a plain-text send alert; structured input keeps
// whatever kind its JSON object carries.
const defaultSendKind = "message"

// maxStdinBytes bounds how much stdin send reads into memory. Bigger input is
// refused with a warning (a hard error would break the caller).
const maxStdinBytes = 16 << 20

// sendRecord is one alert to append: either an already serialised JSON object
// (structured input, business fields kept as they are) or plain text.
type sendRecord struct {
	raw  string
	text string
}

// Send appends alerts from text arguments, one JSON object, or stdin. Like emit,
// it never breaks the caller: it exits 0 whatever happens (warnings go to
// Stderr) unless --strict is given.
func Send(args []string, s Streams) int {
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
	var kind string
	fs := newFlagSet("send")
	c.register(fs)
	fs.StringVar(&kind, "kind", defaultSendKind, "")
	fs.Bool("strict", false, "")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprint(s.Stdout, usage)
			return 0
		}
		return bad("send: %v; alert dropped", err)
	}
	if c.src == "" && os.Getenv("ALERT_SRC") == "" {
		c.src = "alert"
	}
	if kind == "" {
		kind = defaultSendKind
	}

	var problems []string
	var records []sendRecord
	switch {
	case fs.NArg() > 0:
		records, problems = sendArgs(fs.Args(), problems)
	default:
		rs, ps, err := sendStdin(s.Stdin)
		records, problems = rs, append(problems, ps...)
		if err != nil {
			problems = append(problems, err.Error())
		}
	}
	if len(problems) > 0 {
		for _, p := range problems {
			warn(s.Stderr, "send: %s", p)
		}
		if strict {
			return 2
		}
	}
	if len(records) == 0 {
		// No arguments and nothing usable on stdin: nothing to send, nothing to fail.
		warn(s.Stderr, "send: no input; nothing sent")
		if strict {
			return 2
		}
		return 0
	}

	w := c.writer()
	ok := true
	for _, r := range records {
		if r.raw != "" {
			ok = w.EmitRaw(r.raw) && ok
		} else {
			ok = w.Emit(kind, "message", r.text) && ok
		}
	}
	if !ok || !w.Flush(flushTimeout) {
		warn(s.Stderr, "alert not written to %s", alertsFile(c.file))
		if strict {
			return 1
		}
	}
	return 0
}

// sendArgs turns the arguments into records: exactly one JSON object is sent as
// structured input, anything else is joined as one text message. An argument
// that looks like an object but is not one stays text and is reported.
func sendArgs(args []string, problems []string) ([]sendRecord, []string) {
	if len(args) == 1 {
		line, oerr := compactObject(args[0])
		if oerr == nil {
			return []sendRecord{{raw: line}}, problems
		}
		if strings.HasPrefix(strings.TrimSpace(args[0]), "{") {
			problems = append(problems, fmt.Sprintf("argument is not a valid JSON object (%v); sent as text", oerr))
		}
		return []sendRecord{{text: args[0]}}, problems
	}
	return []sendRecord{{text: strings.Join(args, " ")}}, problems
}

// sendStdin reads stdin as one JSON object (also across lines), or line by
// line: an object line stays structured, any other non-empty line is a text
// alert. Empty lines are skipped.
func sendStdin(stdin io.Reader) (records []sendRecord, problems []string, err error) {
	b, err := io.ReadAll(io.LimitReader(stdin, maxStdinBytes+1))
	if err != nil {
		return nil, problems, fmt.Errorf("cannot read stdin: %v", err)
	}
	if len(b) > maxStdinBytes {
		return nil, problems, fmt.Errorf("stdin is larger than %d MiB; not sent", maxStdinBytes>>20)
	}
	if line, oerr := compactObject(string(b)); oerr == nil {
		return []sendRecord{{raw: line}}, problems, nil
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), maxStdinBytes)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" {
			continue
		}
		line, oerr := compactObject(l)
		if oerr == nil {
			records = append(records, sendRecord{raw: line})
			continue
		}
		if strings.HasPrefix(l, "{") {
			problems = append(problems, fmt.Sprintf("line is not a valid JSON object (%v); sent as text", oerr))
		}
		records = append(records, sendRecord{text: l})
	}
	return records, problems, sc.Err()
}
