package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMark(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":1}`:   `{"a":1}`,
		` {"a":1} `: ` {"a":1} `,
		`[1,2]`:     `[unparsable] [1,2]`,
		`{"a":`:     `[unparsable] {"a":`,
		`plain`:     `[unparsable] plain`,
	} {
		if got := mark(in); got != want {
			t.Errorf("mark(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncate(t *testing.T) {
	cfg.maxMsgBytes = 100
	if s := strings.Repeat("a", 100); truncate(s) != s {
		t.Fatal("at the limit must not truncate")
	}
	got := truncate(strings.Repeat("告", 50)) // 150 bytes, cut at 60 = 20 whole runes
	if !strings.HasSuffix(got, "...[truncated 150 bytes]") || !utf8.ValidString(got) {
		t.Fatalf("got %q", got)
	}
	got = truncate("a" + strings.Repeat("告", 50)) // cut at 60 splits a rune
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "a"+strings.Repeat("告", 19)+"...") {
		t.Fatalf("got %q", got)
	}
}

func TestJSONStringKeepsHTMLAndUnicode(t *testing.T) {
	if got := jsonString(`<a&b> "告警"`); got != `"<a&b> \"告警\""` {
		t.Fatalf("got %s", got)
	}
}
