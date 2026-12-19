// Package aggregate is the stateful aggregation the dispatcher runs before its
// rules: an ordered list of count and pair rules. It is pure computation — it
// reads no clock and touches no file — except Load, which reads the rules file.
//
// A rule takes part only while enabled is not false, which is the default. A
// rule that matches an original alert intercepts it (the alert goes to no
// channel); original "keep" sends it on as well.
//
// A configuration mistake (the file missing, bad JSON, an unknown field, an
// invalid matcher or regex) is reported by Load, so the dispatcher stops at
// start-up instead of quietly aggregating nothing.
package aggregate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"time"

	"standeside-alert/internal/match"
)

// Rules is a loaded, checked aggregate rules file.
type Rules struct {
	rules []rule
	loc   *time.Location // where a window_count period starts; nil = UTC
}

type rule struct {
	typ        string // "window_burst" | "window_count" | "pair"
	name       string
	enabled    bool    // false once "enabled": false; a disabled rule takes no part
	drop       bool    // original == "drop", which is the default
	emitFields []field // in key order
	def        string  // the rule's canonical JSON, so a changed definition is noticed

	// window_burst
	when       match.Set
	whenStr    string
	by         []string
	window     time.Duration
	windowStr  string
	threshold  int
	everyAlert bool // once over the threshold, every further alert produces a derived alert

	// window_count (it shares when, by and threshold with window_burst)
	every    time.Duration
	everyStr string

	// pair
	open, close       match.Set
	openStr, closeStr string
	key               string
	keyRe             *regexp.Regexp
	within            time.Duration
	withinStr         string
	repeatEvery       time.Duration // 0 = no reminder
	repeatStr         string        // the repeat duration as written; "0" means none
	maxWait           time.Duration
	maxWaitStr        string
}

type field struct {
	key   string
	value json.RawMessage
}

// fixedFields are the top-level names a derived alert always carries, so
// emit_fields may not use them: ts, kind, the block of each rule type and
// original, the alert it came from.
var fixedFields = map[string]bool{
	"ts": true, "kind": true, "window_burst": true, "window_count": true, "pair": true, "original": true,
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

var commonKeys = map[string]bool{
	"type": true, "name": true, "enabled": true, "original": true, "emit_fields": true,
}

var burstKeys = map[string]bool{
	"when": true, "by": true, "window": true, "threshold": true, "every_alert": true,
}

var tallyKeys = map[string]bool{
	"when": true, "by": true, "every": true, "threshold": true,
}

var pairKeys = map[string]bool{
	"open": true, "close": true, "key": true, "key_regex": true, "within": true, "repeat": true, "max_wait": true,
}

// Load reads the aggregate rules file at path and checks it. Any problem is
// returned as an error. loc is the zone window_count periods are aligned in
// (an hour starts on the hour there, a day at its midnight); nil is UTC.
func Load(path string, loc *time.Location) (*Rules, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data, loc)
}

// Parse checks rules-file bytes and returns the rules, the way Load does for a
// file. The configuration page uses it to try rules that are not saved yet.
func Parse(data []byte, loc *time.Location) (*Rules, error) {
	rs, err := check(data)
	if err != nil {
		return nil, err
	}
	rs.loc = loc
	return rs, nil
}

// Check validates rules-file bytes the way Load does, without reading a file.
func Check(data []byte) error {
	_, err := check(data)
	return err
}

// Len is the number of rules.
func (rs *Rules) Len() int {
	if rs == nil {
		return 0
	}
	return len(rs.rules)
}

// Longest is the longest window, within or every of any rule, or 0 when there
// are none. Disabled rules do not count: they produce nothing, so nothing
// waits on their windows.
func (rs *Rules) Longest() time.Duration {
	if rs == nil {
		return 0
	}
	var longest time.Duration
	for _, r := range rs.rules {
		if !r.enabled {
			continue
		}
		if r.window > longest {
			longest = r.window
		}
		if r.within > longest {
			longest = r.within
		}
		if r.every > longest {
			longest = r.every
		}
	}
	return longest
}

func check(data []byte) (*Rules, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("not valid JSON: %v", err)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, fmt.Errorf("aggregate rules must be a JSON array")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("aggregate rules must be a JSON array: %v", err)
	}
	rs := &Rules{}
	seen := map[string]int{}
	for i, entry := range entries {
		r, err := compileRule(entry)
		if err != nil {
			return nil, fmt.Errorf("%s%v", ruleWhere(i, r.name), err)
		}
		if prev, ok := seen[r.name]; ok {
			return nil, fmt.Errorf("%sduplicate name %q, already used by rule %d", ruleWhere(i, r.name), r.name, prev)
		}
		seen[r.name] = i + 1
		rs.rules = append(rs.rules, r)
	}
	return rs, nil
}

// ruleWhere is the "rule N (name): " prefix errors start with. A rule that has
// no name yet is "rule N: ".
func ruleWhere(i int, name string) string {
	if name == "" {
		return fmt.Sprintf("rule %d: ", i+1)
	}
	return fmt.Sprintf("rule %d (%s): ", i+1, name)
}

func compileRule(entry json.RawMessage) (rule, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(entry, &obj); err != nil {
		return rule{}, fmt.Errorf("not a JSON object: %v", err)
	}
	r := rule{}
	if raw, ok := obj["name"]; ok {
		if err := json.Unmarshal(raw, &r.name); err != nil {
			return rule{}, fmt.Errorf("name: %v", err)
		}
	}
	if raw, ok := obj["type"]; ok {
		if err := json.Unmarshal(raw, &r.typ); err != nil {
			return rule{}, fmt.Errorf("type: %v", err)
		}
	}
	var allowed map[string]bool
	switch r.typ {
	case "window_burst":
		allowed = burstKeys
	case "window_count":
		allowed = tallyKeys
	case "pair":
		allowed = pairKeys
	case "":
		// The type says which fields are allowed, so a rule without one cannot
		// be attributed: the error names no rule name.
		r.name = ""
		return r, fmt.Errorf("type is required")
	default:
		return r, fmt.Errorf("type %q is not \"window_burst\", \"window_count\" or \"pair\"", r.typ)
	}
	for key := range obj {
		if !commonKeys[key] && !allowed[key] {
			return r, fmt.Errorf("unknown field %q", key)
		}
	}
	if r.name == "" {
		return r, fmt.Errorf("name is required")
	}
	if !nameRe.MatchString(r.name) {
		return r, fmt.Errorf("name %q must match [A-Za-z0-9_-]+", r.name)
	}

	r.enabled = true
	if raw, ok := obj["enabled"]; ok {
		if err := json.Unmarshal(raw, &r.enabled); err != nil {
			return r, fmt.Errorf("enabled: %v", err)
		}
	}

	original := "drop"
	if raw, ok := obj["original"]; ok {
		if err := json.Unmarshal(raw, &original); err != nil {
			return r, fmt.Errorf("original: %v", err)
		}
	}
	switch original {
	case "keep":
	case "drop":
		r.drop = true
	default:
		return r, fmt.Errorf("original %q is not \"keep\" or \"drop\"", original)
	}
	fields, err := emitFields(obj["emit_fields"])
	if err != nil {
		return r, err
	}
	r.emitFields = fields

	switch r.typ {
	case "window_burst":
		err = compileBurst(&r, obj)
	case "window_count":
		err = compileTally(&r, obj)
	case "pair":
		err = compilePair(&r, obj)
	}
	if err != nil {
		return r, err
	}
	def, err := canonical(r, original)
	if err != nil {
		return r, err
	}
	r.def = def
	return r, nil
}

func compileBurst(r *rule, obj map[string]json.RawMessage) error {
	if err := compileWhenBy(r, obj); err != nil {
		return err
	}
	r.windowStr = "5m"
	if raw, ok := obj["window"]; ok {
		if err := json.Unmarshal(raw, &r.windowStr); err != nil {
			return fmt.Errorf("window: %v", err)
		}
	}
	d, err := positiveDuration("window", r.windowStr)
	if err != nil {
		return err
	}
	r.window = d
	r.threshold = 3
	if raw, ok := obj["threshold"]; ok {
		if err := json.Unmarshal(raw, &r.threshold); err != nil {
			return fmt.Errorf("threshold: %v", err)
		}
	}
	if r.threshold < 1 {
		return fmt.Errorf("threshold must be at least 1")
	}
	if raw, ok := obj["every_alert"]; ok {
		if err := json.Unmarshal(raw, &r.everyAlert); err != nil {
			return fmt.Errorf("every_alert: %v", err)
		}
	}
	return nil
}

// compileWhenBy reads the when and by a counting rule groups alerts with.
func compileWhenBy(r *rule, obj map[string]json.RawMessage) error {
	when := ""
	if raw, ok := obj["when"]; ok {
		if err := json.Unmarshal(raw, &when); err != nil {
			return fmt.Errorf("when: %v", err)
		}
	}
	set, err := match.Parse(when)
	if err != nil {
		return fmt.Errorf("when: %v", err)
	}
	r.when, r.whenStr = set, when
	if raw, ok := obj["by"]; ok {
		if err := json.Unmarshal(raw, &r.by); err != nil {
			return fmt.Errorf("by: %v", err)
		}
		for _, p := range r.by {
			if !validPath(p) {
				return fmt.Errorf("by: bad field name %q", p)
			}
		}
	}
	return nil
}

func compileTally(r *rule, obj map[string]json.RawMessage) error {
	if err := compileWhenBy(r, obj); err != nil {
		return err
	}
	r.everyStr = "1h"
	if raw, ok := obj["every"]; ok {
		if err := json.Unmarshal(raw, &r.everyStr); err != nil {
			return fmt.Errorf("every: %v", err)
		}
	}
	d, err := positiveDuration("every", r.everyStr)
	if err != nil {
		return err
	}
	if d < time.Minute {
		return fmt.Errorf("every must be at least 1m, the dispatcher runs once a minute")
	}
	r.every = d
	r.threshold = 1
	if raw, ok := obj["threshold"]; ok {
		if err := json.Unmarshal(raw, &r.threshold); err != nil {
			return fmt.Errorf("threshold: %v", err)
		}
	}
	if r.threshold < 1 {
		return fmt.Errorf("threshold must be at least 1")
	}
	return nil
}

func compilePair(r *rule, obj map[string]json.RawMessage) error {
	open, ok := obj["open"]
	if !ok {
		return fmt.Errorf("open is required")
	}
	closeRaw, ok := obj["close"]
	if !ok {
		return fmt.Errorf("close is required")
	}
	var openExpr, closeExpr string
	if err := json.Unmarshal(open, &openExpr); err != nil {
		return fmt.Errorf("open: %v", err)
	}
	if err := json.Unmarshal(closeRaw, &closeExpr); err != nil {
		return fmt.Errorf("close: %v", err)
	}
	set, err := match.Parse(openExpr)
	if err != nil {
		return fmt.Errorf("open: %v", err)
	}
	r.open, r.openStr = set, openExpr
	set, err = match.Parse(closeExpr)
	if err != nil {
		return fmt.Errorf("close: %v", err)
	}
	r.close, r.closeStr = set, closeExpr

	if raw, ok := obj["key"]; ok {
		if err := json.Unmarshal(raw, &r.key); err != nil {
			return fmt.Errorf("key: %v", err)
		}
		if !validPath(r.key) {
			return fmt.Errorf("key: bad field name %q", r.key)
		}
	}
	if raw, ok := obj["key_regex"]; ok {
		if r.key == "" {
			return fmt.Errorf("key is required when key_regex is set")
		}
		var expr string
		if err := json.Unmarshal(raw, &expr); err != nil {
			return fmt.Errorf("key_regex: %v", err)
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return fmt.Errorf("key_regex: %v", err)
		}
		if re.NumSubexp() < 1 {
			return fmt.Errorf("key_regex must have a capturing group")
		}
		r.keyRe = re
	}

	r.withinStr = "1m"
	if raw, ok := obj["within"]; ok {
		if err := json.Unmarshal(raw, &r.withinStr); err != nil {
			return fmt.Errorf("within: %v", err)
		}
	}
	d, err := positiveDuration("within", r.withinStr)
	if err != nil {
		return err
	}
	r.within = d

	repeat := "10m"
	if raw, ok := obj["repeat"]; ok {
		if err := json.Unmarshal(raw, &repeat); err != nil {
			return fmt.Errorf("repeat: %v", err)
		}
	}
	r.repeatStr = repeat
	if repeat == "0" {
		r.repeatEvery = 0
	} else {
		d, err := positiveDuration("repeat", repeat)
		if err != nil {
			return err
		}
		r.repeatEvery = d
	}

	maxWait := "24h"
	if raw, ok := obj["max_wait"]; ok {
		if err := json.Unmarshal(raw, &maxWait); err != nil {
			return fmt.Errorf("max_wait: %v", err)
		}
	}
	d, err = positiveDuration("max_wait", maxWait)
	if err != nil {
		return err
	}
	r.maxWait, r.maxWaitStr = d, maxWait
	return nil
}

// emitFields decodes emit_fields into fields ordered by key. A missing field is
// none; anything that is not a JSON object is an error, as is a key that is one
// of the fixed field names.
func emitFields(raw json.RawMessage) ([]field, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("emit_fields must be a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("emit_fields: %v", err)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		if fixedFields[k] {
			return nil, fmt.Errorf("emit_fields may not set %q, which a derived alert always carries", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fields := make([]field, 0, len(keys))
	for _, k := range keys {
		fields = append(fields, field{key: k, value: bytes.TrimSpace(obj[k])})
	}
	return fields, nil
}

// positiveDuration parses a Go duration string and rejects zero and negative
// values, which a window or a wait can never be.
func positiveDuration(fieldName, s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s: %v", fieldName, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be greater than 0", fieldName)
	}
	return d, nil
}

// validPath is a field path: non-empty segments separated by single dots.
func validPath(p string) bool {
	if p == "" {
		return false
	}
	for _, seg := range bytes.Split([]byte(p), []byte(".")) {
		if len(seg) == 0 {
			return false
		}
	}
	return true
}

// burstDef and pairDef are one rule with its defaults filled in. They are
// marshalled in this field order, so two files that mean the same thing produce
// the same def and a changed definition is visible as a different string.
// enabled is left out while true, so the def of a rule that was never disabled
// is the same string an older state file carries; a disabled rule carries
// "enabled": false, which alone makes its state reset.
type burstDef struct {
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	Enabled    bool            `json:"enabled,omitempty"`
	Original   string          `json:"original"`
	EmitFields json.RawMessage `json:"emit_fields,omitempty"`
	When       string          `json:"when,omitempty"`
	By         []string        `json:"by,omitempty"`
	Window     string          `json:"window"`
	Threshold  int             `json:"threshold"`
	EveryAlert bool            `json:"every_alert"`
}

type tallyDef struct {
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	Enabled    bool            `json:"enabled,omitempty"`
	Original   string          `json:"original"`
	EmitFields json.RawMessage `json:"emit_fields,omitempty"`
	When       string          `json:"when,omitempty"`
	By         []string        `json:"by,omitempty"`
	Every      string          `json:"every"`
	Threshold  int             `json:"threshold"`
}

type pairDef struct {
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	Enabled    bool            `json:"enabled,omitempty"`
	Original   string          `json:"original"`
	EmitFields json.RawMessage `json:"emit_fields,omitempty"`
	Open       string          `json:"open"`
	Close      string          `json:"close"`
	Key        string          `json:"key,omitempty"`
	KeyRegex   string          `json:"key_regex,omitempty"`
	Within     string          `json:"within"`
	Repeat     string          `json:"repeat"`
	MaxWait    string          `json:"max_wait"`
}

func canonical(r rule, original string) (string, error) {
	fields, err := marshalFields(r.emitFields)
	if err != nil {
		return "", err
	}
	var v any
	switch r.typ {
	case "window_count":
		v = tallyDef{
			Type: r.typ, Name: r.name, Enabled: r.enabled, Original: original, EmitFields: fields,
			When: r.whenStr, By: r.by, Every: r.everyStr, Threshold: r.threshold,
		}
	case "window_burst":
		v = burstDef{
			Type: r.typ, Name: r.name, Enabled: r.enabled, Original: original, EmitFields: fields,
			When: r.whenStr, By: r.by, Window: r.windowStr, Threshold: r.threshold, EveryAlert: r.everyAlert,
		}
	case "pair":
		d := pairDef{
			Type: r.typ, Name: r.name, Enabled: r.enabled, Original: original, EmitFields: fields,
			Open: r.openStr, Close: r.closeStr, Within: r.withinStr, Repeat: r.repeatStr, MaxWait: r.maxWaitStr,
		}
		if r.key != "" {
			d.Key = r.key
		}
		if r.keyRe != nil {
			d.KeyRegex = r.keyRe.String()
		}
		v = d
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func marshalFields(fields []field) (json.RawMessage, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	obj := make(map[string]json.RawMessage, len(fields))
	for _, f := range fields {
		obj[f.key] = f.value
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("emit_fields: %v", err)
	}
	return b, nil
}
