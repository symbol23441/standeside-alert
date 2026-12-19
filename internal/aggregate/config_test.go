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
	return check(data)
}

func TestCheckDefaults(t *testing.T) {
	rs, err := loadBytes([]byte(`[{"type":"window_burst","name":"a"}]`))
	if err != nil {
		t.Fatalf("count defaults: %v", err)
	}
	if rs.Len() != 1 {
		t.Fatalf("Len = %d, want 1", rs.Len())
	}
	r := rs.rules[0]
	if r.typ != "window_burst" || r.name != "a" {
		t.Fatalf("rule = %s %q", r.typ, r.name)
	}
	if !r.enabled {
		t.Fatal("enabled = false, want the default true")
	}
	if r.window != 5*time.Minute || r.windowStr != "5m" {
		t.Fatalf("window = %s %q, want 5m", r.window, r.windowStr)
	}
	if r.threshold != 3 || r.everyAlert || !r.drop {
		t.Fatalf("threshold=%d everyAlert=%v drop=%v", r.threshold, r.everyAlert, r.drop)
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
	if p.key != "" || p.keyRe != nil || !p.drop || !p.enabled {
		t.Fatalf("key=%q keyRe=%v drop=%v enabled=%v", p.key, p.keyRe, p.drop, p.enabled)
	}

	rs, err = loadBytes([]byte(`[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","enabled":false}]`))
	if err != nil {
		t.Fatalf("enabled false: %v", err)
	}
	if rs.rules[0].enabled {
		t.Fatal("enabled = true, want false")
	}

	rs, err = loadBytes([]byte(`[{"type":"window_burst","name":"a","every_alert":true}]`))
	if err != nil {
		t.Fatalf("every_alert: %v", err)
	}
	if !rs.rules[0].everyAlert {
		t.Fatal("everyAlert = false, want true")
	}
	if _, err := loadBytes([]byte(`[{"type":"window_burst","name":"a","repeat":false}]`)); err == nil {
		t.Fatal("window_burst still accepts repeat")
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
		{"missing name", `[{"type":"window_burst"}]`, "name", "rule 1: "},
		{"bad name", `[{"type":"window_burst","name":"a b"}]`, "name", "rule 1 (a b): "},
		{"duplicate", `[{"type":"window_burst","name":"a"},{"type":"window_burst","name":"a"}]`, "duplicate", "rule 2 (a): "},
		{"bad when", `[{"type":"window_burst","name":"a","when":"kind="}]`, "when", "rule 1 (a): "},
		{"window words", `[{"type":"window_burst","name":"a","window":"5 minutes"}]`, "window", "rule 1 (a): "},
		{"window zero", `[{"type":"window_burst","name":"a","window":"0s"}]`, "window", "rule 1 (a): "},
		{"window negative", `[{"type":"window_burst","name":"a","window":"-1m"}]`, "window", "rule 1 (a): "},
		{"threshold zero", `[{"type":"window_burst","name":"a","threshold":0}]`, "threshold", "rule 1 (a): "},
		{"original hide", `[{"type":"window_burst","name":"a","original":"hide"}]`, "original", "rule 1 (a): "},
		{"enabled words", `[{"type":"window_burst","name":"a","enabled":"yes"}]`, "enabled", "rule 1 (a): "},
		{"enabled zero", `[{"type":"window_burst","name":"a","enabled":1}]`, "enabled", "rule 1 (a): "},
		{"pair no open", `[{"type":"pair","name":"p","close":"kind=\"c\""}]`, "open", "rule 1 (p): "},
		{"pair no close", `[{"type":"pair","name":"p","open":"kind=\"o\""}]`, "close", "rule 1 (p): "},
		{"bad regex", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","key":"conn","key_regex":"("}]`, "key_regex", "rule 1 (p): "},
		{"regex no group", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","key":"conn","key_regex":"abc"}]`, "key_regex", "rule 1 (p): "},
		{"regex no key", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","key_regex":"(a)"}]`, "key", "rule 1 (p): "},
		{"emit reserved", `[{"type":"window_burst","name":"a","emit_fields":{"kind":"x"}}]`, "emit_fields", "rule 1 (a): "},
		{"emit_kind removed", `[{"type":"window_burst","name":"a","emit_kind":"x"}]`, "unknown field", "rule 1 (a): "},
		{"emit original", `[{"type":"window_burst","name":"a","emit_fields":{"original":1}}]`, "emit_fields", "rule 1 (a): "},
		{"emit pair block", `[{"type":"window_burst","name":"a","emit_fields":{"pair":1}}]`, "emit_fields", "rule 1 (a): "},
		{"emit not object", `[{"type":"window_burst","name":"a","emit_fields":[1]}]`, "emit_fields", "rule 1 (a): "},
		{"count has within", `[{"type":"window_burst","name":"a","within":"1m"}]`, "unknown field", "rule 1 (a): "},
		{"pair has threshold", `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","threshold":3}]`, "unknown field", "rule 1 (p): "},
		{"unknown field", `[{"type":"window_burst","name":"a","foo":1}]`, "unknown field", "rule 1 (a): "},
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
		{"type":"window_burst","name":"a","window":"5m"},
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
	_, err := Load(filepath.Join(t.TempDir(), "no-such.json"), nil)
	if err == nil {
		t.Fatal("Load of a missing file = nil, want error")
	}
	if !os.IsNotExist(err) && !strings.Contains(err.Error(), "no such file") && !strings.Contains(err.Error(), "cannot find") {
		// Any error is enough; the message varies by OS.
	}
}
