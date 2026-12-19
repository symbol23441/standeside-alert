// Package postproc is the post-processing the dispatcher applies to an alert before
// handing it to a text channel: an ordered list of rules, each a condition and an
// action. The first rule whose condition holds decides; no match means the alert is
// sent as written. Anything that goes wrong while applying the rules also means the
// alert is sent as written, so post-processing can never lose an alert.
//
// Configuration (the rules file and the templates it names) is checked in full by
// Load, so a mistake there stops the dispatcher at start-up instead of silently
// falling back to sending alerts as written.
package postproc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"standeside-alert/internal/match"
)

// Action is what happens to an alert.
type Action int

const (
	Raw    Action = iota // send the alert as written
	Render               // send Result.Text
	Filter               // keep the alert off channels people read
)

// Result is the outcome of Apply.
type Result struct {
	Action Action
	Text   string // the rendered message, for Render
	Rule   int    // index of the rule that decided, -1 if none
	Reason string // why the alert is sent as written although a rule matched
	// To is the channel instance ids the deciding rule sends to; nil means every
	// channel. Only a matched render or raw rule sets it.
	To []int
}

// Options is how the dispatcher asks Load to show times.
type Options struct {
	// Location converts the top-level ts field when a template shows it.
	// Nil leaves ts as it was written. The caller loads the IANA name with
	// time.LoadLocation, which rejects an unknown name.
	Location *time.Location
}

// Rules is a loaded, checked rules file.
type Rules struct {
	rules    []rule
	location *time.Location
}

type rule struct {
	action   Action
	when     match.Set
	whenText string // the when expression as written in the rules file
	template *template
	tmplName string // the template file the rule names, "" for filter and raw
	to       []int  // channel instance ids; nil = every channel
}

// ruleJSON is one entry of the rules file.
type ruleJSON struct {
	When     string `json:"when"`
	Action   string `json:"action"`
	Template string `json:"template,omitempty"`
	To       []int  `json:"to,omitempty"`
}

// RuleEntry is one rule as the rules file stores it. Action is "render" (with
// Template), "filter" or "raw" (send the alert as written and stop); Template is
// empty for the last two, and is left out of the file.
type RuleEntry struct {
	When     string `json:"when"`
	Action   string `json:"action"`
	Template string `json:"template,omitempty"`
	To       []int  `json:"to,omitempty"`
}

// Load reads the rules file at path and the templates it names from the templates
// directory next to it. Any problem is returned as an error. opts.Location is the
// zone a template uses when showing the top-level ts field; nil leaves it as written.
func Load(path string, opts Options) (*Rules, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return check(data, filepath.Join(filepath.Dir(path), "templates"), opts, path)
}

// Check validates rules-file bytes the way Load does, without reading a rules
// file. templatesDir is the directory the templates are named in, the same one
// Load uses (the templates directory next to the rules file). A failure is the
// error Load would return for those bytes.
func Check(data []byte, templatesDir string, opts Options) error {
	_, err := check(data, templatesDir, opts, "")
	return err
}

// Entries reads the rules a rules file holds. It is the decode Check uses, so a
// body Entries accepts is the body Check will decode. It does not compile the
// rules: a list can be shown before it is known to be valid.
func Entries(data []byte) ([]RuleEntry, error) {
	var entries []ruleJSON
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, err
	}
	out := make([]RuleEntry, len(entries))
	for i, e := range entries {
		out[i] = RuleEntry{When: e.When, Action: e.Action, Template: e.Template, To: e.To}
	}
	return out, nil
}

// Build compiles entries against an in-memory template set, the way Load
// compiles a rules file against the templates/ directory next to it. It is the
// entry point for a caller that holds a whole configuration set as data — the
// config store's snapshot — instead of loose files. Every problem is returned
// as an error naming the rule, exactly like Load's.
func Build(entries []RuleEntry, templates map[string]string, opts Options) (*Rules, error) {
	rs := &Rules{location: opts.Location}
	for i, e := range entries {
		r, err := ruleJSON{When: e.When, Action: e.Action, Template: e.Template, To: e.To}.compileFrom(func(name string) (*template, error) {
			return templateFrom(templates, name)
		})
		if err != nil {
			return nil, fmt.Errorf("rule %d: %v", i+1, err)
		}
		rs.rules = append(rs.rules, r)
	}
	return rs, nil
}

// templateFrom reads one template out of an in-memory template set, the way
// loadTemplate reads one out of a directory.
func templateFrom(templates map[string]string, name string) (*template, error) {
	if name == "" {
		return nil, fmt.Errorf("no template given")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, fmt.Errorf("template %q: must be a file name in the template set", name)
	}
	text, ok := templates[name]
	if !ok {
		return nil, fmt.Errorf("template %q: not in the template set", name)
	}
	t, err := parseTemplate(text)
	if err != nil {
		return nil, fmt.Errorf("template %q: %v", name, err)
	}
	return t, nil
}

// MarshalRules is the rules file for entries: pretty-printed JSON with a
// trailing newline, the bytes a later Load reads back.
func MarshalRules(entries []RuleEntry) ([]byte, error) {
	if entries == nil {
		entries = []RuleEntry{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(entries); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// check is the one validation path. where names the rules file in errors; "" is
// bytes that do not come from a file.
func check(data []byte, templatesDir string, opts Options, where string) (*Rules, error) {
	entries, err := Entries(data)
	if err != nil {
		return nil, named(where, err)
	}
	rs := &Rules{location: opts.Location}
	for i, e := range entries {
		r, err := ruleJSON{When: e.When, Action: e.Action, Template: e.Template, To: e.To}.compile(templatesDir)
		if err != nil {
			return nil, named(where, fmt.Errorf("rule %d: %v", i+1, err))
		}
		rs.rules = append(rs.rules, r)
	}
	return rs, nil
}

// named prefixes an error with the rules file path, the way Load always has.
// Bytes that were not read from a file are reported without a path.
func named(where string, err error) error {
	if where == "" {
		return err
	}
	return fmt.Errorf("%s: %v", where, err)
}

func (e ruleJSON) compile(dir string) (rule, error) {
	return e.compileFrom(func(name string) (*template, error) { return loadTemplate(dir, name) })
}

// compileFrom compiles one rule against a template source: loadTemplate for a
// rules file on disk, templateFrom for an in-memory set (Build).
func (e ruleJSON) compileFrom(templates func(string) (*template, error)) (rule, error) {
	when, err := match.Parse(e.When)
	if err != nil {
		return rule{}, fmt.Errorf("condition: %v", err)
	}
	seen := map[int]bool{}
	for _, id := range e.To {
		if id <= 0 {
			return rule{}, fmt.Errorf("to: channel id %d must be a positive integer", id)
		}
		if seen[id] {
			return rule{}, fmt.Errorf("to: channel id %d is listed twice", id)
		}
		seen[id] = true
	}
	if len(e.To) > 0 && e.Action == "filter" {
		return rule{}, fmt.Errorf("filter takes no to")
	}
	r, err := e.compileAction(templates, when)
	if len(e.To) > 0 {
		r.to = append([]int(nil), e.To...)
	}
	return r, err
}

func (e ruleJSON) compileAction(templates func(string) (*template, error), when match.Set) (rule, error) {
	switch e.Action {
	case "render":
		t, err := templates(e.Template)
		if err != nil {
			return rule{}, err
		}
		return rule{action: Render, when: when, whenText: e.When, template: t, tmplName: e.Template}, nil
	case "filter":
		if e.Template != "" {
			return rule{}, fmt.Errorf("filter takes no template")
		}
		return rule{action: Filter, when: when, whenText: e.When}, nil
	case "raw":
		if e.Template != "" {
			return rule{}, fmt.Errorf("raw takes no template")
		}
		return rule{action: Raw, when: when, whenText: e.When}, nil
	default:
		return rule{}, fmt.Errorf("unknown action %q", e.Action)
	}
}

// Referencing is the 1-based numbers of the rules that name template.
func (rs *Rules) Referencing(template string) []int {
	if rs == nil {
		return nil
	}
	var ns []int
	for i, r := range rs.rules {
		if r.tmplName == template {
			ns = append(ns, i+1)
		}
	}
	return ns
}

// ChannelRefs maps each channel instance id a rule sends to onto the 1-based
// numbers of the rules that name it.
func (rs *Rules) ChannelRefs() map[int][]int {
	refs := map[int][]int{}
	if rs == nil {
		return refs
	}
	for i, r := range rs.rules {
		for _, id := range r.to {
			refs[id] = append(refs[id], i+1)
		}
	}
	return refs
}

// When is the when expression of rule n (0-based), as written in the rules file.
// ok is false when n is not a rule.
func (rs *Rules) When(n int) (text string, ok bool) {
	if rs == nil || n < 0 || n >= len(rs.rules) {
		return "", false
	}
	return rs.rules[n].whenText, true
}

// matchHook, when set, evaluates a rule's condition instead of match.Set.Match.
// Tests set it to make evaluation fail; it is nil in production.
var matchHook func(match.Set, map[string]any) bool

func matches(when match.Set, alert map[string]any) bool {
	if matchHook != nil {
		return matchHook(when, alert)
	}
	return when.Match(alert)
}

// Apply decides what to send for one alert line. It never fails: problems with the
// line itself mean the alert is sent as written.
func (rs *Rules) Apply(line string) (res Result) {
	res = Result{Action: Raw, Rule: -1}
	if rs == nil || len(rs.rules) == 0 {
		return res
	}
	defer func() {
		if p := recover(); p != nil {
			res = Result{Action: Raw, Rule: res.Rule, Reason: fmt.Sprintf("internal error: %v", p)}
		}
	}()
	alert, err := match.Decode(line)
	if err != nil {
		res.Reason = err.Error()
		return res
	}
	for i, r := range rs.rules {
		// Named before matching, so a panic while evaluating this rule still
		// says which rule it was.
		res.Rule = i
		if !matches(r.when, alert) {
			continue
		}
		if r.action == Filter {
			res.Action = Filter
			return res
		}
		res.To = r.to
		if r.action == Raw {
			return res
		}
		text := r.template.render(alert, line, rs.location)
		if strings.TrimSpace(text) == "" {
			res.Reason = "rendered message is empty"
			return res
		}
		res.Action, res.Text = Render, text
		return res
	}
	res.Rule = -1
	return res
}
