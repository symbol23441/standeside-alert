package aggregate

import (
	"testing"
	"time"
)

// equalBase is a burst and a pair rule the Equal tests compare.
const equalBase = `[` +
	`{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3},` +
	`{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"}` +
	`]`

func TestEqualForReloadAndRestore(t *testing.T) {
	rs, err := Parse([]byte(equalBase), nil)
	if err != nil {
		t.Fatal(err)
	}

	same, err := Parse([]byte(equalBase), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !rs.Equal(same) {
		t.Fatal("two loads of the same text are not equal")
	}

	// The same rules in another layout: key order and whitespace do not count,
	// and neither does an explicit "enabled": true.
	reformatted := `[
	  {"name":"a","threshold":3,"when":"kind=\"f\"","type":"window_burst","enabled":true},
	  {"within":"5s","close":"kind=\"c\"","open":"kind=\"o\"","type":"pair","name":"p"}
	]`
	other, err := Parse([]byte(reformatted), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !rs.Equal(other) {
		t.Fatal("reformatted rules are not equal")
	}

	for name, text := range map[string]string{
		"disabled": `[{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3,"enabled":false},` +
			`{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"}]`,
		"edited": `[{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":5},` +
			`{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"}]`,
		"kept": `[{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3,"original":"keep"},` +
			`{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"}]`,
		"renamed": `[{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3},` +
			`{"type":"pair","name":"q","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"}]`,
		"reordered": `[{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"},` +
			`{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3}]`,
		"removed": `[{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3}]`,
	} {
		changed, err := Parse([]byte(text), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rs.Equal(changed) {
			t.Fatalf("%s: changed rules are equal", name)
		}
	}

	// An empty set and no set are the same thing; a nil location and an empty
	// one likewise.
	empty, err := Parse([]byte(`[]`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var nilRules *Rules
	if !nilRules.Equal(empty) || !empty.Equal(nilRules) || !nilRules.Equal(nilRules) {
		t.Fatal("nil and empty are not equal")
	}
	if nilRules.Equal(rs) || rs.Equal(nilRules) {
		t.Fatal("nil equals a non-empty set")
	}

	// The zone window_count periods align in is part of the comparison, so a
	// settings change is a reload even with identical rule text.
	loc := time.FixedZone("x", 8*3600)
	zoned, err := Parse([]byte(equalBase), loc)
	if err != nil {
		t.Fatal(err)
	}
	if rs.Equal(zoned) {
		t.Fatal("a different location is equal")
	}
	again, err := Parse([]byte(equalBase), loc)
	if err != nil {
		t.Fatal(err)
	}
	if !zoned.Equal(again) {
		t.Fatal("the same location is not equal")
	}
}

// TestReloadSwapFlow walks the documented reload flow: an unchanged file
// swaps to nothing, a broken file keeps the old set, and a changed one swaps
// and resets only the rule that changed.
func TestReloadSwapFlow(t *testing.T) {
	current, err := Parse([]byte(equalBase), nil)
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	current.Offer(st, ev("f", "2026-12-04T05:00:00Z"), at("05:10:00"))

	// The same content again: Equal, so the dispatcher keeps the current set
	// and the state stays exactly as it was.
	next, err := Parse([]byte(equalBase), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !current.Equal(next) {
		t.Fatal("unchanged content reported as a change")
	}

	// A broken edit parses to nothing: the previous set stays in use.
	if _, err := Parse([]byte(`[{"type":"window_burst","name":"a"`), nil); err == nil {
		t.Fatal("broken rules parsed")
	}

	// A real change swaps in, and Prepare resets the changed rule only.
	edited, err := Parse([]byte(`[`+
		`{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":5},`+
		`{"type":"pair","name":"p","open":"kind=\"o\"","close":"kind=\"c\"","within":"5s"}`+
		`]`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if current.Equal(edited) {
		t.Fatal("edited content reported as no change")
	}
	current = edited
	notes := current.Prepare(st)
	if len(notes) != 1 || notes[0] != "a: definition changed, state reset" {
		t.Fatalf("notes %v", notes)
	}
	if _, ok := st.Rules["a"]; ok {
		t.Fatal("changed rule kept state")
	}
	if st.Rules["p"] != nil {
		t.Fatal("untouched rule gained or lost state")
	}
}
