package aggregate

import (
	"encoding/json"
	"testing"
	"time"
)

func countRule(name, when string, threshold int) string {
	return countRuleWindow(name, when, "5m", threshold)
}

// countRuleKeep is a count rule that lets the original alert through, so a
// chain test can watch the derived alerts reach the caller.
func countRuleKeep(name, when string, threshold int) string {
	b, _ := json.Marshal(struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		When      string `json:"when"`
		Window    string `json:"window"`
		Threshold int    `json:"threshold"`
		Original  string `json:"original"`
	}{"window_burst", name, when, "5m", threshold, "keep"})
	return string(b)
}

func countRuleWindow(name, when, window string, threshold int) string {
	b, _ := json.Marshal(struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		When      string `json:"when"`
		Window    string `json:"window"`
		Threshold int    `json:"threshold"`
	}{"window_burst", name, when, window, threshold})
	return string(b)
}

func TestWatermark(t *testing.T) {
	rs, err := check([]byte("[" + countRule("burst", `kind="f"`, 100) + `]`))
	if err != nil {
		t.Fatal(err)
	}
	now := at("05:10:00")
	st := &State{}

	rs.Offer(st, ev("f", "2026-12-04T05:00:00Z"), now)
	if st.Watermark != at("05:00:00").UnixMilli() {
		t.Fatalf("after first line watermark %d", st.Watermark)
	}
	wm := st.Watermark

	rs.Offer(st, `{"kind":"f"}`, now)
	if st.Watermark != wm {
		t.Fatalf("missing ts moved watermark to %d", st.Watermark)
	}
	rs.Offer(st, ev("f", "yesterday"), now)
	if st.Watermark != wm {
		t.Fatalf("bad ts moved watermark to %d", st.Watermark)
	}
	rs.Offer(st, ev("f", "2026-12-04T05:30:00Z"), now)
	if st.Watermark != wm {
		t.Fatalf("future ts moved watermark to %d", st.Watermark)
	}
	rs.Offer(st, ev("f", "2026-12-04T04:00:00Z"), now)
	if st.Watermark != wm {
		t.Fatalf("old ts moved watermark to %d", st.Watermark)
	}

	// Counted before the watermark advances. The 05:00 line, the no-ts line and
	// the unparseable one all count at 05:00. The 04:00 line counts at its own
	// time: 05:00 is not yet a full 5m past it, so it is still inside the window.
	// The future line is not counted at 05:30. Four of the five were counted.
	var cs burstState
	if err := json.Unmarshal(st.Rules["burst"], &cs); err != nil {
		t.Fatal(err)
	}
	var n int
	for _, g := range cs.Groups {
		n += len(g.Times)
	}
	if n != 4 {
		t.Fatalf("counted times %d, want 4", n)
	}

	rs.Tick(st, now, false)
	if st.Watermark != wm {
		t.Fatalf("Tick caughtUp=false moved watermark to %d", st.Watermark)
	}
	rs.Tick(st, now, true)
	if st.Watermark != now.UnixMilli() {
		t.Fatalf("Tick caughtUp watermark %d, want %d", st.Watermark, now.UnixMilli())
	}

	fresh := &State{}
	freshNow := at("05:10:00")
	rs.Offer(fresh, `{"kind":"f"}`, freshNow)
	if fresh.Watermark != freshNow.UnixMilli() {
		t.Fatalf("first line without ts watermark %d, want now", fresh.Watermark)
	}
	if err := json.Unmarshal(fresh.Rules["burst"], &cs); err != nil {
		t.Fatal(err)
	}
	for _, g := range cs.Groups {
		if len(g.Times) != 1 || g.Times[0] != freshNow.UnixMilli() {
			t.Fatalf("counted at %v, want now", g.Times)
		}
	}
}

func TestOfferIgnoresNonObjects(t *testing.T) {
	rs, err := check([]byte("[" + countRule("burst", `kind="f"`, 1) + `]`))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{Watermark: 7}
	for _, line := range []string{"[1,2]", "not json", `"x"`} {
		out := rs.Offer(st, line, at("05:10:00"))
		if out.Drop || out.DroppedBy != nil || out.Derived != nil || out.DerivedBy != nil || out.Notes != nil {
			t.Fatalf("Offer(%q) = %+v, want zero", line, out)
		}
		if st.Watermark != 7 || len(st.Rules) != 0 {
			t.Fatalf("state changed for %q: %+v", line, st)
		}
	}
}

func TestChainFeedsLaterRulesOnly(t *testing.T) {
	// a's window is 1m, so the burst 3m later finds it empty and fires again while
	// b's 5m window still holds the first derived alert. No tick is needed, which
	// matters: a tick advances the watermark and would expire b's count.
	// b keeps originals so the chain below is visible in out.Derived; a derived
	// alert matching a drop rule is absorbed and never reaches the caller.
	rules := `[` + countRuleWindow("a", `kind="x"`, "1m", 2) + `,` + countRuleKeep("b", `window_burst.rule="a"`, 2) + `]`
	rs, err := check([]byte(rules))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	now := at("06:00:00")
	base := at("05:00:00")
	var second Out
	for i := 0; i < 4; i++ {
		ts := base.Add(time.Duration(i) * 10 * time.Second).UTC().Format(time.RFC3339)
		out := rs.Offer(st, ev("x", ts), now)
		if i == 1 {
			second = out
		}
	}
	if len(second.Derived) != 1 || len(second.DerivedBy) != 1 || second.DerivedBy[0] != "a" {
		t.Fatalf("second of first round: %+v", second)
	}
	if kindOf(t, second.Derived[0]) != "agg_window_burst_alert" {
		t.Fatalf("derived kind %s", kindOf(t, second.Derived[0]))
	}

	var again Out
	round2 := base.Add(3 * time.Minute)
	for i := 0; i < 4; i++ {
		ts := round2.Add(time.Duration(i) * 10 * time.Second).UTC().Format(time.RFC3339)
		out := rs.Offer(st, ev("x", ts), at("07:00:00"))
		if i == 1 {
			again = out
		}
	}
	if len(again.Derived) != 2 || len(again.DerivedBy) != 2 || again.DerivedBy[0] != "a" || again.DerivedBy[1] != "b" {
		var ba, bb burstState
		json.Unmarshal(st.Rules["a"], &ba)
		json.Unmarshal(st.Rules["b"], &bb)
		t.Fatalf("second of second round: by=%v derived=%d\na=%s\nb=%s", again.DerivedBy, len(again.Derived), mustJSON(ba), mustJSON(bb))
	}

	swapped := `[` + countRuleKeep("b", `window_burst.rule="a"`, 2) + `,` + countRuleWindow("a", `kind="x"`, "1m", 2) + `]`
	rs, err = check([]byte(swapped))
	if err != nil {
		t.Fatal(err)
	}
	st = &State{}
	for round := 0; round < 3; round++ {
		start := base.Add(time.Duration(round) * 10 * time.Minute)
		for i := 0; i < 4; i++ {
			ts := start.Add(time.Duration(i) * 10 * time.Second).UTC().Format(time.RFC3339)
			out := rs.Offer(st, ev("x", ts), at("07:00:00"))
			for _, by := range out.DerivedBy {
				if by == "b" {
					t.Fatalf("b produced while ordered first: %+v", out)
				}
			}
		}
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

func kindOf(t *testing.T, line string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatal(err)
	}
	s, _ := m["kind"].(string)
	return s
}

func TestChainDropAbsorbsDerived(t *testing.T) {
	// a keeps its originals and only its derived alerts match b, which drops.
	a := `{"type":"window_burst","name":"a","when":"kind=\"x\"","threshold":2,"window":"1m","original":"keep"}`
	b := `{"type":"window_burst","name":"b","when":"window_burst.rule=\"a\"","threshold":2,"window":"5m","original":"drop"}`
	rs, err := check([]byte("[" + a + "," + b + "]"))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	base := at("05:00:00")
	now := at("06:00:00")
	for i := 0; i < 4; i++ {
		ts := base.Add(time.Duration(i) * 10 * time.Second).UTC().Format(time.RFC3339)
		out := rs.Offer(st, ev("x", ts), now)
		if out.Drop {
			t.Fatalf("original x dropped: %+v", out)
		}
	}
	var second Out
	again := base.Add(3 * time.Minute)
	for i := 0; i < 4; i++ {
		ts := again.Add(time.Duration(i) * 10 * time.Second).UTC().Format(time.RFC3339)
		out := rs.Offer(st, ev("x", ts), now)
		if out.Drop {
			t.Fatalf("original x dropped on round 2: %+v", out)
		}
		if i == 1 {
			second = out
		}
	}
	if len(second.Derived) != 1 || second.DerivedBy[0] != "b" || kindOf(t, second.Derived[0]) != "agg_window_burst_alert" {
		t.Fatalf("absorbed chain: %+v", second)
	}
}

func TestPrepareResetsChangedRules(t *testing.T) {
	body := `[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":3}]`
	rs, err := check([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	rs.Offer(st, ev("f", "2026-12-04T05:00:00Z"), at("06:00:00"))
	rs.Offer(st, ev("f", "2026-12-04T05:00:01Z"), at("06:00:00"))
	if st.Rules["burst"] == nil {
		t.Fatal("no state after two offers")
	}
	kept := append([]byte(nil), st.Rules["burst"]...)

	notes := rs.Prepare(st)
	if len(notes) != 0 {
		t.Fatalf("same rules notes %v", notes)
	}
	if string(st.Rules["burst"]) != string(kept) {
		t.Fatal("same rules did not keep state")
	}

	changed, err := check([]byte(`[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":5}]`))
	if err != nil {
		t.Fatal(err)
	}
	notes = changed.Prepare(st)
	if st.Rules["burst"] != nil {
		t.Fatalf("changed def kept state %s", st.Rules["burst"])
	}
	if len(notes) != 1 || notes[0] != "burst: definition changed, state reset" {
		t.Fatalf("notes %v", notes)
	}

	// Put state back, then drop the rule from the file.
	st.Rules["burst"] = kept
	gone, err := check([]byte(`[{"type":"window_burst","name":"other","threshold":3}]`))
	if err != nil {
		t.Fatal(err)
	}
	gone.Prepare(st)
	if _, ok := st.Rules["burst"]; ok {
		t.Fatal("deleted rule's state remains")
	}

	st.Rules["burst"] = json.RawMessage(`"garbage"`)
	notes = rs.Prepare(st)
	if st.Rules["burst"] != nil {
		t.Fatalf("garbage kept: %s", st.Rules["burst"])
	}
	if len(notes) != 1 || notes[0] != "burst: state unreadable, reset" {
		t.Fatalf("garbage notes %v", notes)
	}

	two, err := check([]byte(`[{"type":"window_burst","name":"a","threshold":3},{"type":"window_burst","name":"b","threshold":3}]`))
	if err != nil {
		t.Fatal(err)
	}
	st = &State{}
	two.Offer(st, ev("f", "2026-12-04T05:00:00Z"), at("06:00:00"))
	before := map[string]string{}
	for k, v := range st.Rules {
		before[k] = string(v)
	}
	swapped, err := check([]byte(`[{"type":"window_burst","name":"b","threshold":3},{"type":"window_burst","name":"a","threshold":3}]`))
	if err != nil {
		t.Fatal(err)
	}
	notes = swapped.Prepare(st)
	if len(notes) != 0 {
		t.Fatalf("reorder notes %v", notes)
	}
	for k, v := range before {
		if string(st.Rules[k]) != v {
			t.Fatalf("reorder lost %s", k)
		}
	}
}

func TestStateRoundTrips(t *testing.T) {
	rs := burstRules(t, "")
	now := at("06:00:00")
	direct := &State{}
	via := &State{}
	lines := []string{
		ev("f", "2026-12-04T05:00:00Z", "host", "a"),
		ev("f", "2026-12-04T05:01:00Z", "host", "a"),
	}
	for _, line := range lines {
		rs.Offer(direct, line, now)
		rs.Offer(via, line, now)
	}
	b, err := json.Marshal(via)
	if err != nil {
		t.Fatal(err)
	}
	via = &State{}
	if err := json.Unmarshal(b, via); err != nil {
		t.Fatal(err)
	}
	third := ev("f", "2026-12-04T05:02:00Z", "host", "a")
	want := rs.Offer(direct, third, now)
	got := rs.Offer(via, third, now)
	if len(got.Derived) != len(want.Derived) || (len(got.Derived) > 0 && got.Derived[0] != want.Derived[0]) {
		t.Fatalf("after round trip\n got %+v\nwant %+v", got, want)
	}
}
