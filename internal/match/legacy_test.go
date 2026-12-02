package match

import (
	"encoding/json"
	"strings"
	"testing"
)

// legacyText is today's voice fieldString: strings as they are, nil → "",
// everything else via json.Marshal, which HTML-escapes <, >, &.
func legacyText(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func mustParseLegacy(t *testing.T, expr string) Set {
	t.Helper()
	s, err := ParseLegacy(expr, legacyText)
	if err != nil {
		t.Fatalf("ParseLegacy(%q): %v", expr, err)
	}
	return s
}

func TestParseLegacyValid(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"kind=command_failed",
		"kind=command_failed|dispatch_failing",
		"kind=command_failed|dispatch_failing, host=db1",
		"phone_call=true",
		"kind=",
		"kind=a|",
		"kind=|a",
		"a=b, ,c=d",
		"host = db1",
	}
	for _, expr := range cases {
		t.Run(expr, func(t *testing.T) {
			if _, err := ParseLegacy(expr, legacyText); err != nil {
				t.Fatalf("ParseLegacy(%q): %v", expr, err)
			}
		})
	}
}

// The legacy grammar has no quotes and no regex, so a new-syntax expression
// (and a name the grammar cannot read) is a syntax error.
func TestParseLegacyInvalid(t *testing.T) {
	cases := []string{
		`kind!="a"`,
		`a..b=c`,
		`.a=c`,
		`a b=c`,
		`=a`,
		`a=b,=c`,
	}
	for _, expr := range cases {
		t.Run(expr, func(t *testing.T) {
			if _, err := ParseLegacy(expr, legacyText); err == nil {
				t.Fatalf("ParseLegacy(%q) accepted a bad expression", expr)
			}
		})
	}
}

// ParseLegacy reproduces today's voiceMatch: comma is and, "|" is alternatives,
// both sides are trimmed, and a missing or empty field never matches. An empty
// alternative never matches. Values are compared with the formatter the caller
// passes, so HTML-escaped object text is the legacy form.
func TestParseLegacyMatch(t *testing.T) {
	line := `{"kind":"command_failed","host":"db1","msg":"a <b> & c","ok":true,"no":false,"z":null,"n":2,"empty":"","d":{"html":"<x>"},"arr":["<"]}`
	a := alert(t, line)

	cases := []struct {
		name, expr string
		want       bool
	}{
		{"empty rules match all", "", true},
		{"blank rules match all", "  ,  ", true},

		{"one alternative", "kind=command_failed", true},
		{"other alternative", "kind=command_failed|dispatch_failing", true},
		{"second alternative hits", "kind=dispatch_failing|command_failed", true},
		{"neither alternative", "kind=disk_full|ok", false},

		{"both rules hold", "kind=command_failed|dispatch_failing, host=db1", true},
		{"second rule fails", "kind=command_failed, host=web1", false},
		{"whitespace around tokens", " kind = command_failed , host = db1 ", true},

		// Every alternative is empty, so nothing matches, including a present value.
		// These must return false and must not panic.
		{"empty alternatives, present field", "kind=", false},
		{"only empty alternatives, present field", "kind=|", false},
		{"bare name, present field", "kind", false},

		{"missing field never matches", "gone=x", false},
		{"missing field, empty alternative still no", "gone=", false},
		{"present empty string never matches", "empty=x", false},
		{"present empty string, empty alternative still no", "empty=", false},
		{"empty alternative among others does not match the empty got", "empty=|x", false},

		{"bool true is the JSON text", "ok=true", true},
		{"bool true is not the word True", "ok=True", false},
		{"bool false", "no=false", true},
		{"number", "n=2", true},
		// fieldString's nil case runs before json.Marshal, so a JSON null is ""
		// and, like a missing field, never matches.
		{"null is empty, like a missing field", "z=null", false},
		{"null does not match empty either", "z=", false},

		{"string is not HTML-escaped", "msg=a <b> & c", true},
		{"object is HTML-escaped JSON", `d={"html":"\u003cx\u003e"}`, true},
		{"object unescaped text does not match", `d={"html":"<x>"}`, false},
		{"array is HTML-escaped JSON", `arr=["\u003c"]`, true},
		{"array unescaped text does not match", `arr=["<"]`, false},

		{"not a JSON object: every field missing", "kind=x", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fields := a
			if c.name == "not a JSON object: every field missing" {
				fields = nil
			}
			got := mustParseLegacy(t, c.expr).Match(fields)
			if got != c.want {
				t.Fatalf("Match(%q) = %v, want %v", c.expr, got, c.want)
			}
		})
	}
}

// The formatter is the syntax's: the same object text matches unescaped when
// the caller passes Text, and HTML-escaped when it passes the legacy formatter.
func TestParseLegacyFormatter(t *testing.T) {
	a := alert(t, `{"d":{"html":"<x>&"}}`)
	escaped, err := ParseLegacy(`d={"html":"\u003cx\u003e\u0026"}`, legacyText)
	if err != nil {
		t.Fatal(err)
	}
	if !escaped.Match(a) {
		t.Fatal("legacy formatter did not match HTML-escaped JSON")
	}
	raw, err := ParseLegacy(`d={"html":"<x>&"}`, Text)
	if err != nil {
		t.Fatal(err)
	}
	if !raw.Match(a) {
		t.Fatal("Text formatter did not match unescaped JSON")
	}
	if escaped.Match(alert(t, `{"d":{"html":"nope"}}`)) {
		t.Fatal("legacy formatter matched the wrong object")
	}
	if strings.Contains(Text(mustLookup(t, a, "d")), `\u003c`) {
		t.Fatal("Text escaped HTML; the two formatters would not differ")
	}
}

func mustLookup(t *testing.T, a map[string]any, path string) any {
	t.Helper()
	v, ok := Lookup(a, path)
	if !ok {
		t.Fatalf("Lookup %s", path)
	}
	return v
}
