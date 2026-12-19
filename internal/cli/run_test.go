package cli

import (
	"strings"
	"testing"
)

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{lines: 2, max: 10}
	tb.Write([]byte("aaa\nbbb\n"))
	tb.Write([]byte("ccc\n"))
	if s := tb.String(); s != "bbb\nccc" {
		t.Fatalf("%q", s)
	}
	tb.Write([]byte(strings.Repeat("x", 30)))
	if s := tb.String(); s != strings.Repeat("x", 10) {
		t.Fatalf("%q", s)
	}
}

func TestQuoteArgs(t *testing.T) {
	if s := quoteArgs([]string{"ls", "-l", "a b", "it's", ""}); s != `ls -l 'a b' 'it'\''s' ''` {
		t.Fatal(s)
	}
}
