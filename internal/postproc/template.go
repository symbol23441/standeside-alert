package postproc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"standeside-alert/internal/match"
)

// templateName is a template's file name: it starts with a letter or a digit and
// then only those, plus ".", "_" and "-". No separator, no leading dot, at most
// 64 bytes, so it can only ever name a file inside the templates directory.
var templateName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidTemplateName reports whether name may be a template file.
func ValidTemplateName(name string) bool {
	return templateName.MatchString(name)
}

// CheckTemplate parses a template's text the way a save does. A template that
// does not parse must not be written.
func CheckTemplate(text string) error {
	_, err := parseTemplate(text)
	return err
}

// A template is message text with ${field} placeholders; ${a.b} reaches into nested
// objects. A "$" not followed by "{" is literal. There are no conditions or loops.
// ${_rest} and ${_raw} are the only names starting with "_" that mean something.
type template struct {
	parts []part
	// referenced is the first path segment of every placeholder besides _rest and _raw.
	referenced map[string]bool
}

// part is either literal text or a field path.
type part struct {
	literal string
	field   string
}

// MissingValue is shown for a placeholder whose field the alert does not have.
const MissingValue = "-"

func loadTemplate(dir, name string) (*template, error) {
	if name == "" {
		return nil, fmt.Errorf("no template given")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, fmt.Errorf("template %q: must be a file name in %s", name, dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, fmt.Errorf("template %q: %v", name, err)
	}
	t, err := parseTemplate(string(data))
	if err != nil {
		return nil, fmt.Errorf("template %q: %v", name, err)
	}
	return t, nil
}

func parseTemplate(s string) (*template, error) {
	t := &template{referenced: map[string]bool{}}
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			t.parts = append(t.parts, part{literal: s})
			return t, nil
		}
		t.parts = append(t.parts, part{literal: s[:i]})
		end := strings.IndexByte(s[i:], '}')
		if end < 0 {
			return nil, fmt.Errorf("unclosed placeholder at %q", clip(s[i:], 20))
		}
		field := strings.TrimSpace(s[i+2 : i+end])
		if err := checkPlaceholder(field); err != nil {
			return nil, err
		}
		if !validPath(field) {
			return nil, fmt.Errorf("bad placeholder %q", s[i:i+end+1])
		}
		t.parts = append(t.parts, part{field: field})
		if field != "_rest" && field != "_raw" {
			t.referenced[strings.SplitN(field, ".", 2)[0]] = true
		}
		s = s[i+end+1:]
	}
}

// checkPlaceholder rejects the two ways a "_" name can be wrong: a path under
// _rest or _raw, or any other name that starts with "_".
func checkPlaceholder(field string) error {
	top := field
	if i := strings.IndexByte(field, '.'); i >= 0 {
		top = field[:i]
	}
	switch top {
	case "_rest", "_raw":
		if strings.Contains(field, ".") {
			return fmt.Errorf("bad placeholder ${%s}", field)
		}
	default:
		if strings.HasPrefix(top, "_") {
			return fmt.Errorf("bad placeholder ${%s}", field)
		}
	}
	return nil
}

// validPath accepts field names separated by single dots: "msg", "detail.code".
func validPath(p string) bool {
	if p == "" {
		return false
	}
	for _, seg := range strings.Split(p, ".") {
		if seg == "" || strings.ContainsAny(seg, "${} \t\n") {
			return false
		}
	}
	return true
}

// shown is the layout of a ts that ALERT_TZ converted: no fraction, with the zone offset.
const shown = "2006-01-02 15:04:05 -07:00"

func (t *template) render(alert map[string]any, line string, loc *time.Location) string {
	var b strings.Builder
	written := false
	for _, src := range t.lines() {
		expanded := expandLine(src, alert, line, t.referenced, loc)
		if strings.TrimSpace(expanded) == "" && restLine(src) {
			// ${_rest} stood on this line by itself and expanded to nothing,
			// so the line and the newline that separated it are left out,
			// whether it was the first line or a later one.
			continue
		}
		if written {
			b.WriteByte('\n')
		}
		written = true
		b.WriteString(expanded)
	}
	return b.String()
}

// lines is the template split into source lines, each a run of parts. A newline
// that separated two lines is kept on neither of them.
func (t *template) lines() [][]part {
	var lines [][]part
	var cur []part
	flush := func() {
		lines = append(lines, cur)
		cur = nil
	}
	for _, p := range t.parts {
		lit := p.literal
		field := p.field
		for {
			nl := strings.IndexByte(lit, '\n')
			if nl < 0 {
				cur = append(cur, part{literal: lit, field: field})
				break
			}
			// A newline closes the current source line. The field, if this part
			// has one, belongs to the text before the newline; the text after
			// it starts the next line on its own.
			cur = append(cur, part{literal: lit[:nl], field: field})
			field = ""
			flush()
			lit = lit[nl+1:]
		}
	}
	if len(cur) > 0 || len(lines) == 0 {
		flush()
	}
	return lines
}

// expandLine renders one source line. It never adds a newline of its own.
func expandLine(parts []part, alert map[string]any, line string, referenced map[string]bool, loc *time.Location) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.literal)
		switch p.field {
		case "":
		case "_raw":
			b.WriteString(line)
		case "_rest":
			b.WriteString(rest(alert, line, referenced, loc))
		default:
			b.WriteString(fieldText(alert, p.field, loc))
		}
	}
	return b.String()
}

// restLine reports whether the source line is a ${_rest} with nothing else on it.
func restLine(parts []part) bool {
	saw := false
	for _, p := range parts {
		if strings.TrimSpace(p.literal) != "" {
			return false
		}
		if p.field == "" {
			continue
		}
		if p.field != "_rest" || saw {
			return false
		}
		saw = true
	}
	return saw
}

// fieldText is what a placeholder shows. A top-level ts is converted when loc is
// set and the value parses; anything else is match.Text, or "-" when missing.
func fieldText(alert map[string]any, path string, loc *time.Location) string {
	v, ok := match.Lookup(alert, path)
	if !ok {
		return MissingValue
	}
	if path == "ts" {
		return showTS(v, loc)
	}
	return match.Text(v)
}

// showTS converts a string ts into loc. An unparsable or non-string ts, and a nil
// loc, are shown as written.
func showTS(v any, loc *time.Location) string {
	s, ok := v.(string)
	if !ok || loc == nil {
		return match.Text(v)
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	return parsed.In(loc).Format(shown)
}

// rest lists the top-level members the template did not name, in the order they
// appear in line. A duplicate key keeps its first position and its last value.
func rest(alert map[string]any, line string, referenced map[string]bool, loc *time.Location) string {
	var b strings.Builder
	first := true
	for _, key := range orderedKeys(line) {
		if referenced[key] {
			continue
		}
		v, ok := alert[key]
		if !ok {
			continue
		}
		if !first {
			b.WriteByte('\n')
		}
		first = false
		b.WriteString(key)
		b.WriteString(": ")
		if key == "ts" {
			b.WriteString(showTS(v, loc))
		} else {
			b.WriteString(match.Text(v))
		}
	}
	return b.String()
}

// orderedKeys is the top-level member names of a JSON object, in the order they
// first appear. A duplicate name is listed once, at its first position.
func orderedKeys(line string) []string {
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	seen := map[string]bool{}
	for dec.More() {
		tok, err = dec.Token()
		if err != nil {
			return keys
		}
		key, ok := tok.(string)
		if !ok {
			return keys
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
		if err := skipValue(dec); err != nil {
			return keys
		}
	}
	return keys
}

// skipValue consumes one JSON value. The decoder is already positioned at it.
func skipValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'), json.Delim('['):
		for dec.More() {
			if tok == json.Delim('{') {
				if _, err := dec.Token(); err != nil { // the member name
					return err
				}
			}
			if err := skipValue(dec); err != nil {
				return err
			}
		}
		_, err = dec.Token() // the closing delimiter
		return err
	default:
		return nil
	}
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}
