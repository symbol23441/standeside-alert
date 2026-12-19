package aggregate

import (
	"fmt"
	"testing"
	"time"
)

// twoBursts is two independent burst rules with state the lifecycle tests can
// keep and reset selectively.
const twoBursts = `[` +
	`{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3,"window":"1h","original":"keep"},` +
	`{"type":"window_burst","name":"b","when":"kind=\"g\"","threshold":3,"window":"1h","original":"keep"}` +
	`]`

func TestDisabledRuleTakesNoPart(t *testing.T) {
	// A disabled rule neither intercepts nor counts, whatever its original
	// says: nothing is written, nothing comes out.
	rs, err := check([]byte(`[{"type":"window_burst","name":"d","when":"kind=\"f\"","threshold":1,"window":"1h","enabled":false}]`))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	out := rs.Offer(st, ev("f", "2026-12-04T05:00:00Z"), at("05:10:00"))
	if out.Drop || out.DroppedBy != nil || len(out.Derived) != 0 || len(out.Notes) != 0 {
		t.Fatalf("disabled rule reacted: %+v", out)
	}
	if len(st.Rules) != 0 || st.Watermark != at("05:00:00").UnixMilli() {
		t.Fatalf("disabled rule wrote state: %+v", st)
	}
	if out = rs.Tick(st, at("05:20:00"), true); len(out.Derived) != 0 || len(out.Notes) != 0 || len(st.Rules) != 0 {
		t.Fatalf("disabled rule ticked: %+v", out)
	}
	if rs.Longest() != 0 {
		t.Fatalf("Longest %s for a disabled rule", rs.Longest())
	}

	// A disabled rule in the middle of a chain is passed over: the alert the
	// first rule derived reaches the third, and the middle one never counts it.
	chain := `[` +
		`{"type":"window_burst","name":"p","when":"kind=\"x\"","threshold":2,"window":"1h","original":"keep"},` +
		`{"type":"window_burst","name":"mid","when":"window_burst.rule=\"p\"","threshold":5,"window":"1h","enabled":false},` +
		`{"type":"window_burst","name":"tail","when":"window_burst.rule=\"p\"","threshold":1,"window":"1h","original":"keep"}` +
		`]`
	cs, err := check([]byte(chain))
	if err != nil {
		t.Fatal(err)
	}
	st = &State{}
	base := at("05:00:00")
	// The second x alert crosses p's threshold; its derived alert skips mid
	// and fires tail in the same offer.
	for i := 0; i < 2; i++ {
		ts := base.Add(time.Duration(i) * 10 * time.Second).UTC().Format(time.RFC3339)
		out := cs.Offer(st, ev("x", ts), at("05:10:00"))
		if i == 0 && len(out.Derived) != 0 {
			t.Fatalf("offer 0 derived %v", out.Derived)
		}
		if i == 1 && (len(out.Derived) != 2 || fmt.Sprint(out.DerivedBy) != "[p tail]") {
			t.Fatalf("chain past a disabled rule: %+v", out)
		}
	}
	if _, ok := st.Rules["mid"]; ok {
		t.Fatalf("disabled rule holds state: %s", st.Rules["mid"])
	}
}

func TestDisablingResetsOnlyThatRule(t *testing.T) {
	rs, err := check([]byte(twoBursts))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	fillBothRules(t, rs, st)

	disabled, err := check([]byte(`[` +
		`{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3,"window":"1h","original":"keep"},` +
		`{"type":"window_burst","name":"b","when":"kind=\"g\"","threshold":3,"window":"1h","original":"keep","enabled":false}` +
		`]`))
	if err != nil {
		t.Fatal(err)
	}
	keptA := string(st.Rules["a"])
	notes := disabled.Prepare(st)
	if len(notes) != 1 || notes[0] != "b: disabled, state reset" {
		t.Fatalf("notes %v", notes)
	}
	if _, ok := st.Rules["b"]; ok {
		t.Fatalf("disabled rule kept state: %s", st.Rules["b"])
	}
	if string(st.Rules["a"]) != keptA {
		t.Fatal("disable touched the other rule's state")
	}
	// While disabled, b counts nothing.
	if out := disabled.Offer(st, ev("g", "2026-12-04T05:30:00Z"), at("05:31:00")); len(out.Derived) != 0 {
		t.Fatalf("disabled rule fired: %+v", out)
	}

	// Re-enabling starts from zero: the first new alert does not fire, the
	// third one of a fresh burst does.
	notes = rs.Prepare(st)
	if len(notes) != 0 {
		t.Fatalf("re-enable notes %v", notes)
	}
	c := newClock("05:40:00")
	for i, ts := range []string{"05:40:00", "05:40:10", "05:40:20"} {
		out := rs.Offer(st, ev("g", "2026-12-04T"+ts+"Z"), c.now())
		want := 0
		if i == 2 {
			want = 1
		}
		if len(out.Derived) != want {
			t.Fatalf("re-enabled offer %s derived %d, want %d", ts, len(out.Derived), want)
		}
	}
}

func TestRenamingResetsTheRenamedRule(t *testing.T) {
	one := `[{"type":"window_burst","name":"b","when":"kind=\"g\"","threshold":3,"window":"1h","original":"keep"}]`
	rs, err := check([]byte(one))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	c := newClock("05:00:00")
	for _, ts := range []string{"05:00:00", "05:00:10"} {
		rs.Offer(st, ev("g", "2026-12-04T"+ts+"Z"), c.now())
	}
	if st.Rules["b"] == nil {
		t.Fatal("no state before the rename")
	}

	renamed, err := check([]byte(`[{"type":"window_burst","name":"c","when":"kind=\"g\"","threshold":3,"window":"1h","original":"keep"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if notes := renamed.Prepare(st); len(notes) != 0 {
		t.Fatalf("rename notes %v", notes)
	}
	if _, ok := st.Rules["b"]; ok {
		t.Fatal("old name kept state")
	}
	if _, ok := st.Rules["c"]; ok {
		t.Fatal("new name starts with state")
	}
	// From zero: the first offer after the rename does not fire.
	if out := renamed.Offer(st, ev("g", "2026-12-04T05:05:00Z"), at("05:06:00")); len(out.Derived) != 0 {
		t.Fatalf("renamed rule fired on a fresh count: %+v", out)
	}
}

func TestDeletingResetsOnlyTheDeletedRule(t *testing.T) {
	rs, err := check([]byte(twoBursts))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	fillBothRules(t, rs, st)

	onlyA, err := check([]byte(`[{"type":"window_burst","name":"a","when":"kind=\"f\"","threshold":3,"window":"1h","original":"keep"}]`))
	if err != nil {
		t.Fatal(err)
	}
	keptA := string(st.Rules["a"])
	if notes := onlyA.Prepare(st); len(notes) != 0 {
		t.Fatalf("delete notes %v", notes)
	}
	if _, ok := st.Rules["b"]; ok {
		t.Fatal("deleted rule kept state")
	}
	if string(st.Rules["a"]) != keptA {
		t.Fatal("delete touched the other rule's state")
	}
}

func TestOriginalDefaultsToIntercepted(t *testing.T) {
	rs := burstRules(t, "")
	st := &State{}
	matched := rs.Offer(st, ev("f", "2026-12-04T05:00:00Z", "host", "a"), at("05:10:00"))
	if !matched.Drop || len(matched.DroppedBy) != 1 || matched.DroppedBy[0] != "burst" {
		t.Fatalf("default kept the original: %+v", matched)
	}
	other := rs.Offer(st, ev("g", "2026-12-04T05:00:10Z"), at("05:10:00"))
	if other.Drop || len(other.DroppedBy) != 0 {
		t.Fatalf("unmatched alert dropped: %+v", other)
	}

	keep := burstRules(t, `"original":"keep"`)
	kept := keep.Offer(st, ev("f", "2026-12-04T05:00:20Z", "host", "a"), at("05:10:00"))
	if kept.Drop || len(kept.DroppedBy) != 0 {
		t.Fatalf("keep dropped the original: %+v", kept)
	}
}

// fillBothRules gives both rules of twoBursts saved state, without firing
// either: two counts under a and one under b.
func fillBothRules(t *testing.T, rs *Rules, st *State) {
	t.Helper()
	c := newClock("05:00:00")
	for _, line := range []string{
		ev("f", "2026-12-04T05:00:00Z"),
		ev("f", "2026-12-04T05:00:10Z"),
		ev("g", "2026-12-04T05:00:20Z"),
	} {
		if out := rs.Offer(st, line, c.now()); len(out.Derived) != 0 || out.Drop {
			t.Fatalf("fill offer derived %v drop %v", out.Derived, out.Drop)
		}
	}
	if st.Rules["a"] == nil || st.Rules["b"] == nil {
		t.Fatalf("no state after the fill: %v", st.Rules)
	}
}
