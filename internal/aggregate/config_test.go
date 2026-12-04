package aggregate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loadBytes is Load without a file, so the tests can hand rules in as text.
func loadBytes(data []byte) (*Rules, error) {
	return check(data, Options{})
}

func TestCheckDefaults(t *testing.T) {
	rs, err := loadBytes([]byte(`[{"type":"count","name":"a"}]`))
	if err != nil {
		t.Fatalf("count defaults: %v", err)
	}
	if rs.Len() != 1 {
		t.Fatalf("Len = %d, want 1", rs.Len())
	}
	r := rs.rules[0]
	if r.typ != "count" || r.name != "a" {
		t.Fatalf("rule = %s %q", r.typ, r.name)
	}
	if r.window != 5*time.Minute || r.windowStr != "5m" {
		t.Fatalf("window = %s %q, want 5m", r.window, r.windowStr)
	}
	if r.threshold != 3 || !r.repeat || r.drop || r.emitKind != "a" {
		t.Fatalf("threshold=%d repeat=%v drop=%v emitKind=%q", r.threshold, r.repeat, r.drop, r.emitKind)
	}
	if r.when.Match(map[string]any{"kind": "x"}) != true {
		t.Fatal("empty when should match every alert")
	}

	rs, err = loadBytes([]byte(`[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\""}]`))
	if err != nil {
		t.Fatalf("pair defaults: %v", err)
	}
	p := rs.rules[0]
	if p.within != time.Minute || p.withinStr != "1m" {
		t.Fatalf("within = %s %q, want 1m", p.within, p.withinStr)
	}
	if p.repeatEvery != 10*time.Minute || p.maxWait != 24*time.Hour {
		t.Fatalf("repeatEvery=%s maxWait=%s", p.repeatEvery, p.maxWait)
	}
	if p.key != "" || p.keyRe != nil || p.drop || p.emitKind != "p" {
		t.Fatalf("key=%q keyRe=%v drop=%v emitKind=%q", p.key, p.keyRe, p.drop, p.emitKind)
	}

	rs, err = loadBytes([]byte(`[{"type":"count","name":"a","repeat":false}]`))
	if err != nil {
		t.Fatalf("count repeat false: %v", err)
	}
	if rs.rules[0].repeat {
		t.Fatal("repeat = true, want false")
	}

	rs, err = loadBytes([]byte(`[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","repeat":"0"}]`))
	if err != nil {
		t.Fatalf("pair repeat 0: %v", err)
	}
	if rs.rules[0].repeatEvery != 0 {
		t.Fatalf("repeatEvery = %s, want 0", rs.rules[0].repeatEvery)
	}
}

func TestCheckErrors(t *testing.T) {
	cases := []struct {
		name string
		in   string
		has  string
		pfx  string
	}{
		{"not array", `{}`, "array", ""},
		{"missing type", `[{"name":"a"}]`, "type", "rule 1: "},
		{"bad type", `[{"type":"sum","name":"a"}]`, "type", "rule 1 (a): "},
		{"missing name", `[{"type":"count"}]`, "name", "rule 1: "},
		{"bad name", `[{"type":"count","name":"a b"}]`, "name", "rule 1 (a b): "},
		{"duplicate", `[{"type":"count","name":"a"},{"type":"count","name":"a"}]`, "duplicate", "rule 2 (a): "},
		{"bad when", `[{"type":"count","name":"a","when":"kind="}]`, "when", "rule 1 (a): "},
		{"window words", `[{"type":"count","name":"a","window":"5 minutes"}]`, "window", "rule 1 (a): "},
		{"window zero", `[{"type":"count","name":"a","window":"0s"}]`, "window", "rule 1 (a): "},
		{"window negative", `[{"type":"count","name":"a","window":"-1m"}]`, "window", "rule 1 (a): "},
		{"threshold zero", `[{"type":"count","name":"a","threshold":0}]`, "threshold", "rule 1 (a): "},
		{"original hide", `[{"type":"count","name":"a","original":"hide"}]`, "original", "rule 1 (a): "},
		{"pair no open", `[{"type":"pair","name":"p","close":"kind=\"c\""}]`, "open", "rule 1 (p): "},
		{"pair no close", `[{"type":"pair","name":"p","open":"kind=\"o\""}]`, "close", "rule 1 (p): "},
		{"bad regex", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","key":"conn","key_regex":"("}]`, "key_regex", "rule 1 (p): "},
		{"regex no group", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","key":"conn","key_regex":"abc"}]`, "key_regex", "rule 1 (p): "},
		{"regex no key", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","key_regex":"(a)"}]`, "key", "rule 1 (p): "},
		{"emit reserved", `[{"type":"count","name":"a","emit_fields":{"kind":"x"}}]`, "emit_fields", "rule 1 (a): "},
		{"emit not object", `[{"type":"count","name":"a","emit_fields":[1]}]`, "emit_fields", "rule 1 (a): "},
		{"count has within", `[{"type":"count","name":"a","within":"1m"}]`, "unknown field", "rule 1 (a): "},
		{"pair has threshold", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","threshold":3}]`, "unknown field", "rule 1 (p): "},
		{"unknown field", `[{"type":"count","name":"a","foo":1}]`, "unknown field", "rule 1 (a): "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Check([]byte(c.in))
			if err == nil {
				t.Fatalf("Check(%s) = nil, want error containing %q", c.in, c.has)
			}
			msg := err.Error()
			if !strings.Contains(msg, c.has) {
				t.Fatalf("error %q does not contain %q", msg, c.has)
			}
			if c.pfx != "" && !strings.HasPrefix(msg, c.pfx) {
				t.Fatalf("error %q does not start with %q", msg, c.pfx)
			}
		})
	}
}

func TestCheckEmpty(t *testing.T) {
	if err := Check([]byte(`[]`)); err != nil {
		t.Fatalf("Check([]) = %v, want nil", err)
	}
	rs, err := loadBytes([]byte(`[]`))
	if err != nil {
		t.Fatalf("load []: %v", err)
	}
	if rs.Len() != 0 || rs.Longest() != 0 {
		t.Fatalf("Len=%d Longest=%s, want 0 0", rs.Len(), rs.Longest())
	}
}

func TestLongest(t *testing.T) {
	rs, err := loadBytes([]byte(`[
		{"type":"count","name":"a","window":"5m"},
		{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	if rs.Longest() != 5*time.Minute {
		t.Fatalf("Longest = %s, want 5m", rs.Longest())
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "no-such.json"), Options{})
	if err == nil {
		t.Fatal("Load of a missing file = nil, want error")
	}
	if !os.IsNotExist(err) && !strings.Contains(err.Error(), "no such file") && !strings.Contains(err.Error(), "cannot find") {
		// Any error is enough; the message varies by OS.
	}
}
