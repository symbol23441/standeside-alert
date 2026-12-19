package cli

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseEmitArgs(t *testing.T) {
	kind, kv, probs := parseEmitArgs([]string{"k", "a=1", "b:=2", ":=x", "=y", "c:=nope"})
	if kind != "k" || len(probs) != 3 || fmt.Sprintf("%s", kv) != "[a 1 b 2 c nope _args [:=x =y]]" {
		t.Fatal(kind, kv, probs)
	}
}

func TestHasFlag(t *testing.T) {
	for args, want := range map[string]bool{
		"--strict k": true, "--src s --strict k": true, "-strict=true": true,
		"k --strict": false, "--src --strict k": false, "-- --strict": false,
	} {
		if hasFlag(strings.Fields(args), "strict") != want {
			t.Error(args)
		}
	}
}
