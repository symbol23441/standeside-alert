package envfile

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Update rewrites an EnvironmentFile so that each key in changes has the given
// value, and writes the result to w.
//
// Only a changed key's own lines move. Comments, blank lines, lines that are
// not assignments, and every other key stay where they are, bytes included.
// A key that already occurs is rewritten on its last line, which is the one
// systemd uses; its earlier lines are removed, so a later edit does not bring
// the old value back. An empty value removes the key. A new key goes right
// under the commented-out line that documents it ("#KEY=default", the way the
// template lists every setting), so it lands in its own section and the default
// stays visible; a key with no such line is appended.
//
// A value is written bare when it is safe to: no leading or trailing space,
// and none of space, tab, '"', '\', '#', ';', '$'. Anything else, including a
// value that is only spaces, is wrapped in double quotes with those characters
// escaped. The line ending of an existing file is kept; a file with none, and
// a key that is appended, uses "\n".
func Update(w io.Writer, r io.Reader, changes map[string]string) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	nl := "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		nl = "\r\n"
	}
	text := string(data)
	lines := splitLines(text)

	// Where each key's assignment lines are, so the last one can be rewritten
	// and the earlier ones removed.
	pos := map[string][]int{}
	for i, line := range lines {
		key, _, ok, perr := parseLine(strings.TrimRight(line, "\r"))
		if perr != nil || !ok {
			continue
		}
		pos[key] = append(pos[key], i)
	}

	// The commented-out "#KEY=..." line of each key, where a new value belongs.
	anchor := map[string]int{}
	for i, line := range lines {
		if key := commentedKey(strings.TrimRight(line, "\r")); key != "" {
			anchor[key] = i
		}
	}
	after := map[int][]string{}

	drop := map[int]bool{}
	// Append in key order, so two runs of the same change produce the same file.
	keys := make([]string, 0, len(changes))
	for key := range changes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var appended []string
	for _, key := range keys {
		value := changes[key]
		at := pos[key]
		if value == "" {
			for _, i := range at {
				drop[i] = true
			}
			continue
		}
		if len(at) == 0 {
			if i, ok := anchor[key]; ok {
				after[i] = append(after[i], formatLine(key, value))
				continue
			}
			appended = append(appended, formatLine(key, value))
			continue
		}
		last := at[len(at)-1]
		for _, i := range at[:len(at)-1] {
			drop[i] = true
		}
		lines[last] = rewriteLine(lines[last], key, value)
	}

	var b strings.Builder
	for i, line := range lines {
		if drop[i] {
			continue
		}
		b.WriteString(line)
		// The last line of a file that had no trailing newline carries none,
		// unless a new key follows it.
		if i < len(lines)-1 || strings.HasSuffix(text, "\n") || len(after[i]) > 0 {
			b.WriteString(nl)
		}
		for n, added := range after[i] {
			b.WriteString(added)
			if n < len(after[i])-1 || i < len(lines)-1 || strings.HasSuffix(text, "\n") {
				b.WriteString(nl)
			}
		}
	}
	if len(appended) > 0 && b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
		b.WriteString(nl)
	}
	for _, line := range appended {
		b.WriteString(line)
		b.WriteString(nl)
	}
	_, err = io.WriteString(w, b.String())
	return err
}

// commentedKey is the key of a commented-out assignment such as "#KEY=value" or
// "# KEY=value", or "" when line is not one. Prose comments do not qualify: the
// name must be an environment variable name directly followed by '='.
func commentedKey(line string) string {
	rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "#")
	if !ok {
		return ""
	}
	rest = strings.TrimLeft(rest, " \t")
	eq := strings.IndexByte(rest, '=')
	if eq <= 0 {
		return ""
	}
	key := rest[:eq]
	for i, c := range key {
		letter := c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		if !letter && (i == 0 || c < '0' || c > '9') {
			return ""
		}
	}
	return key
}

// UpdateFile applies changes to the EnvironmentFile at path. It writes a
// temporary file in the same directory and renames it over path, and the
// result keeps path's mode. A path that does not exist yet is created with
// mode 0600. changes is applied in full or not at all: a failure leaves the
// original file as it was.
func UpdateFile(path string, changes map[string]string) error {
	data, err := os.ReadFile(path)
	mode := os.FileMode(0o600)
	switch {
	case err == nil:
		fi, serr := os.Stat(path)
		if serr != nil {
			return serr
		}
		mode = fi.Mode().Perm()
	case os.IsNotExist(err):
		data = nil
	default:
		return err
	}
	var buf bytes.Buffer
	if err := Update(&buf, bytes.NewReader(data), changes); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".envfile-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(buf.Bytes())
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp)
		return errors.Join(werr, cerr)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// rewriteLine replaces the value of the assignment on line, keeping whatever
// introduced the key: indentation, an "export" prefix, and the spacing before '='.
func rewriteLine(line, key, value string) string {
	raw := strings.TrimRight(line, "\r")
	eq := strings.LastIndexByte(assignmentHead(raw), '=')
	if eq < 0 {
		return formatLine(key, value)
	}
	return raw[:eq+1] + formatValue(value)
}

// assignmentHead is the part of a line up to and including the '=' of its
// assignment. A quoted value can itself hold an '=' that must not move.
func assignmentHead(line string) string {
	eq := strings.IndexByte(line, '=')
	if eq < 0 {
		return line
	}
	return line[:eq+1]
}

// formatLine is how a key that was not in the file is appended.
func formatLine(key, value string) string {
	return key + "=" + formatValue(value)
}

// formatValue quotes value when it would not survive a round trip bare.
func formatValue(value string) string {
	if needsQuotes(value) {
		return `"` + escape(value) + `"`
	}
	return value
}

// needsQuotes reports whether value has to be quoted to come back unchanged.
// A leading or trailing space would be trimmed on read, and the listed
// characters are either special to a shell reading the file or to this parser.
func needsQuotes(value string) bool {
	if value == "" {
		return false
	}
	if strings.TrimSpace(value) != value {
		return true
	}
	return strings.ContainsAny(value, " \t\"\\#;$")
}

// escape applies the escapes Parse understands: ", \, newline, carriage
// return and tab. Anything else is written as itself.
func escape(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// splitLines splits s into lines without their endings. A trailing newline
// produces no extra empty line, matching how a scanner sees the file.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}
