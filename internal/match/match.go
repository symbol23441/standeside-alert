// Package match evaluates Alertmanager-style matcher expressions against one alert.
//
// A set is "name op value" matchers joined by commas; every matcher must hold.
// An empty expression matches every alert. Value formatting is a property of the
// syntax: new-syntax sets compare against Text, and a later legacy parser can
// pass its own formatter when it builds a Set.
package match

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Op is one matcher operator.
type Op int

const (
	OpEq    Op = iota // =
	OpNot             // !=
	OpRe              // =~
	OpNotRe           // !~
)

// Formatter turns a field value into the text a matcher compares against.
type Formatter func(any) string

// Set is a parsed expression. The zero value matches every alert.
type Set struct {
	matchers []matcher
	text     Formatter
}

type matcher struct {
	path   string
	op     Op
	value  string
	re     *regexp.Regexp
	legacy bool // an empty field never matches, even when an alternative is empty
}

// Parse parses an Alertmanager-style matcher expression.
//
//	name op "value" [, name op "value"]...
//
// Whitespace around tokens is allowed, and the whole expression may be wrapped
// in braces. The value is a Go double-quoted string. A regex is anchored, so it
// matches the whole value. An empty or blank expression matches every alert.
func Parse(expr string) (Set, error) {
	s, err := parse(expr, Text)
	if err != nil {
		return Set{}, err
	}
	return s, nil
}

// parse builds a Set that formats values with text. ParseLegacy builds its own
// Set with the voice channel's formatter; both are evaluated by Set.Match.
func parse(expr string, text Formatter) (Set, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return Set{text: text}, nil
	}
	if strings.HasPrefix(expr, "{") {
		// The closing brace is the last character, so a '}' inside a quoted
		// value (an object compared as JSON) is not taken for it.
		if !strings.HasSuffix(strings.TrimRight(expr, " \t\n\r"), "}") {
			return Set{}, fmt.Errorf("unclosed '{'")
		}
		expr = strings.TrimSpace(expr)
		expr = strings.TrimSpace(expr[1 : len(expr)-1])
		if expr == "" {
			return Set{text: text}, nil
		}
	}
	var ms []matcher
	for expr != "" {
		m, rest, err := parseMatcher(expr)
		if err != nil {
			return Set{}, err
		}
		ms = append(ms, m)
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, ",") {
			return Set{}, fmt.Errorf("expected ',' or end, got %q", clip(rest))
		}
		expr = strings.TrimSpace(rest[1:])
		if expr == "" {
			return Set{}, fmt.Errorf("trailing ','")
		}
	}
	return Set{matchers: ms, text: text}, nil
}

func parseMatcher(expr string) (matcher, string, error) {
	name, rest, err := parseName(expr)
	if err != nil {
		return matcher{}, "", err
	}
	rest = strings.TrimSpace(rest)
	op, rest, err := parseOp(rest)
	if err != nil {
		return matcher{}, "", err
	}
	rest = strings.TrimSpace(rest)
	value, rest, err := parseValue(rest)
	if err != nil {
		return matcher{}, "", err
	}
	m := matcher{path: name, op: op, value: value}
	if op == OpRe || op == OpNotRe {
		re, err := regexp.Compile("^(?:" + value + ")$")
		if err != nil {
			return matcher{}, "", fmt.Errorf("bad regex %q: %v", value, err)
		}
		m.re = re
	}
	return m, rest, nil
}

// parseName reads a dotted path. A name ends at whitespace or an operator, and
// may not contain '=', '!', '~', ',', '{', '}', or '"'.
func parseName(expr string) (string, string, error) {
	i := 0
	for i < len(expr) {
		r, size := utf8.DecodeRuneInString(expr[i:])
		if r == utf8.RuneError && size == 1 {
			return "", "", fmt.Errorf("invalid UTF-8 in name")
		}
		if strings.ContainsRune(" \t\n\r=!~,{}'\"", r) {
			break
		}
		i += size
	}
	name := expr[:i]
	if name == "" {
		return "", "", fmt.Errorf("expected a field name, got %q", clip(expr))
	}
	if !validPath(name) {
		return "", "", fmt.Errorf("bad field name %q", name)
	}
	return name, expr[i:], nil
}

// validPath is the template path rule: non-empty segments separated by single dots.
func validPath(p string) bool {
	if p == "" {
		return false
	}
	for _, seg := range strings.Split(p, ".") {
		if seg == "" {
			return false
		}
	}
	return true
}

func parseOp(expr string) (Op, string, error) {
	switch {
	case strings.HasPrefix(expr, "=~"):
		return OpRe, expr[2:], nil
	case strings.HasPrefix(expr, "!~"):
		return OpNotRe, expr[2:], nil
	case strings.HasPrefix(expr, "!="):
		return OpNot, expr[2:], nil
	case strings.HasPrefix(expr, "="):
		return OpEq, expr[1:], nil
	default:
		return 0, "", fmt.Errorf("expected an operator, got %q", clip(expr))
	}
}

// parseValue reads one Go double-quoted string and unquotes it.
func parseValue(expr string) (string, string, error) {
	if !strings.HasPrefix(expr, `"`) {
		return "", "", fmt.Errorf("expected a double-quoted value, got %q", clip(expr))
	}
	i := 1
	for i < len(expr) {
		switch expr[i] {
		case '\\':
			if i+1 >= len(expr) {
				return "", "", fmt.Errorf("unclosed string")
			}
			i += 2
		case '"':
			raw := expr[:i+1]
			v, err := strconv.Unquote(raw)
			if err != nil {
				return "", "", fmt.Errorf("bad string %s: %v", raw, err)
			}
			return v, expr[i+1:], nil
		default:
			i++
		}
	}
	return "", "", fmt.Errorf("unclosed string")
}

// ParseLegacy parses the voice channel's original ALERT_VOICE_MATCH grammar and
// returns a Set evaluated by the same Match as Parse. text is how that syntax
// shows a field: the voice channel passes its fieldString formatting.
//
// Rules are "field=v1|v2" separated by commas, and every rule must hold. An
// empty or blank expression matches every alert. Names, alternatives, and the
// spaces around "=" are trimmed. "|" separates alternatives, and an empty
// alternative never matches. A missing field or an empty field never matches,
// whatever the alternatives say. A name is one path segment or several joined
// by dots; a quote or an operator character in it is the new syntax, not this
// one, and is rejected so a bad ALERT_VOICE_MATCH fails at startup.
func ParseLegacy(expr string, text Formatter) (Set, error) {
	var ms []matcher
	for _, rule := range strings.Split(expr, ",") {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		field, alts, _ := strings.Cut(rule, "=")
		field = strings.TrimSpace(field)
		if !validPath(field) || strings.ContainsAny(field, " \t=!~\"'{}") {
			return Set{}, fmt.Errorf("bad field name %q", field)
		}
		parts := strings.Split(alts, "|")
		values := make([]string, 0, len(parts))
		for _, a := range parts {
			a = strings.TrimSpace(a)
			if a == "" {
				continue
			}
			values = append(values, regexp.QuoteMeta(a))
		}
		var re *regexp.Regexp
		if len(values) > 0 {
			var err error
			re, err = regexp.Compile("^(?:" + strings.Join(values, "|") + ")$")
			if err != nil {
				return Set{}, fmt.Errorf("bad alternative %q: %v", alts, err)
			}
		}
		ms = append(ms, matcher{path: field, op: OpRe, value: strings.Join(values, "|"), re: re, legacy: true})
	}
	return Set{matchers: ms, text: text}, nil
}

// Match reports whether every matcher holds. A missing field compares as "".
func (s Set) Match(alert map[string]any) bool {
	text := s.text
	if text == nil {
		text = Text
	}
	for _, m := range s.matchers {
		got := ""
		if v, ok := Lookup(alert, m.path); ok {
			got = text(v)
		}
		if m.legacy && (got == "" || m.re == nil) {
			return false
		}
		eq := false
		switch m.op {
		case OpEq, OpNot:
			eq = got == m.value
		case OpRe, OpNotRe:
			eq = m.re.MatchString(got)
		}
		neg := m.op == OpNot || m.op == OpNotRe
		if eq == neg {
			return false
		}
	}
	return true
}

// Lookup follows a dotted path through nested objects. ok is false when any
// step is missing or not an object; a present JSON null returns (nil, true).
func Lookup(alert map[string]any, path string) (any, bool) {
	var cur any = alert
	for _, key := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = obj[key]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// Text shows a field value the way a template does: strings as they are,
// anything else as JSON with HTML left unescaped. Numbers decoded with
// json.Number keep the digits they were written with.
func Text(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Decode decodes one JSON object, keeping numbers as json.Number so their text
// survives. It is the alert form Match and Text expect.
func Decode(line string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("not valid JSON: %v", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("not valid JSON: extra data after the object")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("not a JSON object")
	}
	return obj, nil
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 20 {
		return string(r[:20]) + "..."
	}
	return s
}
