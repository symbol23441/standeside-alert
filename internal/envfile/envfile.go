// Package envfile reads a systemd EnvironmentFile.
//
// A file is KEY=VALUE lines. A '#' or ';' starts a comment only when it is the
// first non-space character of a line. A value may be wrapped in double quotes,
// in which case backslash escapes a quote, a backslash, a newline, a carriage
// return or a tab. Any other escape is kept as written, backslash included,
// which is what systemd does. Nothing else is expanded: $NAME stays as written. The same
// key later in the file replaces an earlier one. A line with no '=' is ignored,
// the way systemd ignores a line that is not an assignment.
package envfile

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// Parse reads an EnvironmentFile. The returned map is never nil. A malformed
// quoted value is an error that names the line it is on; the map is then nil.
func Parse(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	// A quoted value can hold an escaped newline that is still one logical line
	// only when it arrives already joined; the file itself is line oriented, so
	// a newline inside quotes is a missing closer.
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), "\r")
		key, value, ok, err := parseLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", n, err)
		}
		if !ok {
			continue
		}
		out[key] = value
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseLine parses one EnvironmentFile line. ok is false for a blank line, a
// comment, or a line that is not an assignment.
func parseLine(line string) (key, value string, ok bool, err error) {
	trim := strings.TrimLeftFunc(line, unicode.IsSpace)
	if trim == "" || strings.HasPrefix(trim, "#") || strings.HasPrefix(trim, ";") {
		return "", "", false, nil
	}
	body := trim
	if rest, found := strings.CutPrefix(body, "export "); found {
		body = strings.TrimLeftFunc(rest, unicode.IsSpace)
	}
	eq := strings.IndexByte(body, '=')
	if eq < 0 {
		return "", "", false, nil
	}
	key = strings.TrimSpace(body[:eq])
	if key == "" || strings.ContainsFunc(key, unicode.IsSpace) {
		return "", "", false, fmt.Errorf("invalid variable name %q", strings.TrimSpace(body[:eq]))
	}
	raw := strings.TrimLeftFunc(body[eq+1:], unicode.IsSpace)
	value, err = parseValue(raw)
	if err != nil {
		return "", "", false, err
	}
	return key, value, true, nil
}

// parseValue reads a value. An unquoted value keeps a trailing comment, because
// systemd only treats '#' as a comment at the start of a line; surrounding
// spaces are trimmed. A quoted value keeps its spaces and applies escapes.
func parseValue(raw string) (string, error) {
	if !strings.HasPrefix(raw, "\"") {
		return strings.TrimRightFunc(raw, unicode.IsSpace), nil
	}
	var b strings.Builder
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		if c == '"' {
			rest := strings.TrimSpace(raw[i+1:])
			if rest != "" {
				return "", fmt.Errorf("trailing %q after a quoted value", rest)
			}
			return b.String(), nil
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if i+1 >= len(raw) {
			return "", fmt.Errorf("unterminated escape")
		}
		i++
		switch raw[i] {
		case '"', '\\':
			b.WriteByte(raw[i])
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		default:
			// systemd keeps a backslash it does not recognise, and so does this,
			// so a file the service runs with is one --web will start with.
			b.WriteByte('\\')
			b.WriteByte(raw[i])
		}
	}
	return "", fmt.Errorf("unterminated quoted value")
}
