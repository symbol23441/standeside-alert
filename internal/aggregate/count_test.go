package aggregate

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// at parses "05:38:46" as a UTC moment on 2026-12-04.
func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, "2026-12-04T"+s+"Z")
	if err != nil {
		panic(err)
	}
	return t
}

// ev builds one alert line: kind, ts, then alternating key/value pairs.
func ev(kind, ts string, kv ...string) string {
	var b strings.Builder
	b.WriteString(`{"kind":`)
	kb, _ := json.Marshal(kind)
	b.Write(kb)
	b.WriteString(`,"ts":`)
	tb, _ := json.Marshal(ts)
	b.Write(tb)
	for i := 0; i+1 < len(kv); i += 2 {
		b.WriteByte(',')
		key, _ := json.Marshal(kv[i])
		b.Write(key)
		b.WriteByte(':')
		val, _ := json.Marshal(kv[i+1])
		b.Write(val)
	}
	b.WriteByte('}')
	return b.String()
}

func burstRules(t *testing.T, extra string) *Rules {
	t.Helper()
	return rulesWith(t, "burst", extra, true)
}

// rulesWith builds one count rule. grouped adds the by: ["host"] the burst tests
// count on; the cap test counts everything as one group.
func rulesWith(t *testing.T, name, extra string, grouped bool) *Rules {
	t.Helper()
	body := `{"type":"count","name":"` + name + `","when":"kind=\"f\""`
	if !strings.Contains(extra, `"threshold"`) {
		body += `,"threshold":3`
	}
	if !strings.Contains(extra, `"window"`) {
		body += `,"window":"5m"`
	}
	if grouped {
		body += `,"by":["host"]`
	}
	if extra != "" {
		body += "," + extra
	}
	body += "}"
	rs, err := check([]byte("["+body+"]"), Options{Host: "dc02"})
	if err != nil {
		t.Fatalf("rules: %v", err)
	}
	return rs
}

func mustObj(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("unmarshal %s: %v", line, err)
	}
	return m
}

func str(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

func num(m map[string]any, k string) float64 {
	v, _ := m[k].(float64)
	return v
}

func TestCountFiresAtThreshold(t *testing.T) {
	rs := burstRules(t, "")
	st := &State{}
	now := at("06:00:00")

	lines := []string{
		ev("f", "2026-12-04T05:00:00Z", "host", "a"),
		ev("f", "2026-12-04T05:01:00Z", "host", "a"),
		ev("f", "2026-12-04T05:02:00Z", "host", "a"),
	}
	for i, line := range lines[:2] {
		out := rs.Offer(st, line, now)
		if len(out.Derived) != 0 {
			t.Fatalf("offer %d derived %d, want 0", i, len(out.Derived))
		}
	}
	third := lines[2]
	out := rs.Offer(st, third, now)
	if len(out.Derived) != 1 {
		t.Fatalf("third derived %d, want 1: %+v", len(out.Derived), out)
	}
	m := mustObj(t, out.Derived[0])
	if str(m, "kind") != "burst" || str(m, "aggregate") != "burst" || str(m, "type") != "count" {
		t.Fatalf("identity fields: %v", m)
	}
	if num(m, "count") != 3 || num(m, "threshold") != 3 || str(m, "window") != "5m" {
		t.Fatalf("count fields: count=%v threshold=%v window=%v", m["count"], m["threshold"], m["window"])
	}
	group, _ := m["group"].(map[string]any)
	if str(group, "host") != "a" || len(group) != 1 {
		t.Fatalf("group = %v", m["group"])
	}
	if str(m, "first_ts") != "2026-12-04T05:00:00.000Z" || str(m, "last_ts") != "2026-12-04T05:02:00.000Z" {
		t.Fatalf("span %v .. %v", m["first_ts"], m["last_ts"])
	}
	if str(m, "ts") != "2026-12-04T05:02:00.000Z" {
		t.Fatalf("ts = %v", m["ts"])
	}
	if str(m, "src") != "alert-dispatch" || str(m, "host") != "dc02" {
		t.Fatalf("src=%v host=%v", m["src"], m["host"])
	}
	wantLast := map[string]any{}
	if err := json.Unmarshal([]byte(third), &wantLast); err != nil {
		t.Fatal(err)
	}
	last, _ := m["last"].(map[string]any)
	if str(last, "kind") != "f" || str(last, "host") != "a" || str(last, "ts") != "2026-12-04T05:02:00Z" || len(last) != len(wantLast) {
		t.Fatalf("last = %v, want %v", last, wantLast)
	}

	fourth := ev("f", "2026-12-04T05:02:30Z", "host", "a")
	out = rs.Offer(st, fourth, now)
	if len(out.Derived) != 0 {
		t.Fatalf("fourth derived %v, want none while firing", out.Derived)
	}
}

func TestCountWindowSlides(t *testing.T) {
	rs := burstRules(t, "")
	st := &State{}
	now := at("06:00:00")
	for _, ts := range []string{"2026-12-04T05:00:00Z", "2026-12-04T05:01:00Z", "2026-12-04T05:06:00Z"} {
		out := rs.Offer(st, ev("f", ts, "host", "a"), now)
		if len(out.Derived) != 0 {
			t.Fatalf("derived at %s: %v", ts, out.Derived)
		}
	}
}

func TestCountGroupsAreSeparate(t *testing.T) {
	rs := burstRules(t, "")
	st := &State{}
	now := at("06:00:00")
	lines := []string{
		ev("f", "2026-12-04T05:00:00Z", "host", "a"),
		ev("f", "2026-12-04T05:00:10Z", "host", "a"),
		ev("f", "2026-12-04T05:00:20Z", "host", "b"),
		ev("f", "2026-12-04T05:00:30Z", "host", "b"),
	}
	for _, line := range lines {
		out := rs.Offer(st, line, now)
		if len(out.Derived) != 0 {
			t.Fatalf("derived %v", out.Derived)
		}
	}
}

func TestCountRepeatsEachWindow(t *testing.T) {
	rs := burstRules(t, "")
	st := &State{}
	for _, ts := range []string{"05:00:00", "05:01:00", "05:02:00"} {
		out := rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), at("06:00:00"))
		if ts != "05:02:00" && len(out.Derived) != 0 {
			t.Fatalf("derived at %s", ts)
		}
		if ts == "05:02:00" && len(out.Derived) != 1 {
			t.Fatalf("fire derived %d", len(out.Derived))
		}
	}
	var got []string
	for minute := 3; minute <= 12; minute++ {
		ts := at(sprintfMin(minute))
		if minute <= 10 {
			out := rs.Offer(st, ev("f", ts.UTC().Format(time.RFC3339), "host", "a"), at("06:00:00"))
			if len(out.Derived) != 0 {
				t.Fatalf("offer %s derived %v", sprintfMin(minute), out.Derived)
			}
		}
		out := rs.Tick(st, ts, true)
		if len(out.Derived) != 0 {
			got = append(got, sprintfMin(minute)+":"+out.Derived[0])
		}
	}
	if len(got) != 2 {
		t.Fatalf("ticks with derived: %d\n%v", len(got), got)
	}
	m7 := mustObj(t, got[0][len("05:07:00:"):])
	if num(m7, "count") != 5 || str(m7, "ts") != "2026-12-04T05:07:00.000Z" {
		t.Fatalf("05:07 count=%v ts=%v", m7["count"], m7["ts"])
	}
	m12 := mustObj(t, got[1][len("05:12:00:"):])
	if num(m12, "count") != 3 || str(m12, "ts") != "2026-12-04T05:12:00.000Z" {
		t.Fatalf("05:12 count=%v ts=%v", m12["count"], m12["ts"])
	}
}

func sprintfMin(minute int) string {
	return time.Date(2026, 12, 4, 5, minute, 0, 0, time.UTC).Format("15:04:05")
}

func TestCountGoesQuietBelowThreshold(t *testing.T) {
	rs := burstRules(t, "")
	st := &State{}
	for _, ts := range []string{"05:00:00", "05:01:00", "05:02:00"} {
		rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), at("06:00:00"))
	}
	out := rs.Tick(st, at("05:07:00"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("quiet tick derived %v", out.Derived)
	}
	for i, ts := range []string{"05:20:00", "05:21:00", "05:22:00"} {
		out = rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), at("06:00:00"))
		want := 0
		if i == 2 {
			want = 1
		}
		if len(out.Derived) != want {
			t.Fatalf("re-fire at %s derived %d, want %d", ts, len(out.Derived), want)
		}
	}
}

func TestCountRepeatFalse(t *testing.T) {
	rs := burstRules(t, `"repeat":false`)
	st := &State{}
	for _, ts := range []string{"05:00:00", "05:01:00", "05:02:00"} {
		out := rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), at("06:00:00"))
		if ts == "05:02:00" && len(out.Derived) != 1 {
			t.Fatalf("initial fire derived %d", len(out.Derived))
		}
	}
	for minute := 3; minute <= 10; minute++ {
		ts := at(sprintfMin(minute))
		rs.Offer(st, ev("f", ts.UTC().Format(time.RFC3339), "host", "a"), at("06:00:00"))
		out := rs.Tick(st, ts, true)
		if len(out.Derived) != 0 {
			t.Fatalf("repeat=false tick %s derived %v", sprintfMin(minute), out.Derived)
		}
	}
	// Below threshold at 05:07 already (window holds 05:03..05:07 = 5, wait that's still >= 3).
	// After the window slides past the burst: at 05:12 the times 05:03..05:07 expire
	// (wm-window = 05:07), leaving 05:08..05:10 = 3, still at threshold.
	// Keep ticking with no new alerts until the group is quiet, then fire again.
	for minute := 11; minute <= 20; minute++ {
		out := rs.Tick(st, at(sprintfMin(minute)), true)
		if len(out.Derived) != 0 {
			t.Fatalf("tick %s derived while repeat=false", sprintfMin(minute))
		}
	}
	for i, ts := range []string{"05:20:00", "05:21:00", "05:22:00"} {
		out := rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), at("06:00:00"))
		want := 0
		if i == 2 {
			want = 1
		}
		if len(out.Derived) != want {
			t.Fatalf("re-fire at %s derived %d, want %d", ts, len(out.Derived), want)
		}
	}
}

func TestCountDropOriginal(t *testing.T) {
	rs := burstRules(t, `"original":"drop"`)
	st := &State{}
	now := at("06:00:00")
	match := rs.Offer(st, ev("f", "2026-12-04T05:00:00Z", "host", "a"), now)
	if !match.Drop || len(match.DroppedBy) != 1 || match.DroppedBy[0] != "burst" {
		t.Fatalf("matching drop=%v by=%v", match.Drop, match.DroppedBy)
	}
	other := rs.Offer(st, ev("g", "2026-12-04T05:00:01Z", "host", "a"), now)
	if other.Drop || len(other.DroppedBy) != 0 {
		t.Fatalf("non-matching drop=%v by=%v", other.Drop, other.DroppedBy)
	}
}

func TestCountCaps(t *testing.T) {
	rs := burstRules(t, "")
	st := &State{}
	now := at("06:00:00")
	var notes []string
	for i := 0; i < 1001; i++ {
		out := rs.Offer(st, ev("f", "2026-12-04T05:00:00Z", "host", hostName(i)), now)
		notes = append(notes, out.Notes...)
	}
	raw := st.Rules["burst"]
	cs := countState{}
	if err := json.Unmarshal(raw, &cs); err != nil {
		t.Fatalf("state: %v", err)
	}
	if len(cs.Groups) != 1000 {
		t.Fatalf("groups = %d, want 1000", len(cs.Groups))
	}
	if len(notes) == 0 {
		t.Fatal("expected a note when dropping the oldest group")
	}

	big := rulesWith(t, "big", `"threshold":2000,"window":"1h"`, false)
	st = &State{}
	base := at("05:00:00")
	now = at("07:00:00")
	for i := 0; i < 2500; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond).UTC().Format(time.RFC3339Nano)
		big.Offer(st, ev("f", ts), now)
	}
	cs = countState{}
	if err := json.Unmarshal(st.Rules["big"], &cs); err != nil {
		t.Fatal(err)
	}
	var n int
	for _, g := range cs.Groups {
		n = len(g.Times)
	}
	if n != 2000 {
		t.Fatalf("times = %d, want 2000", n)
	}
}

func hostName(i int) string {
	return fmt.Sprintf("h%04d", i)
}

func TestDerivedLineIsStable(t *testing.T) {
	rs, err := check([]byte(`[{"type":"count","name":"burst","when":"kind=\"f\"","threshold":1,"window":"5m","emit_fields":{"level":"critical","b":1}}]`), Options{Host: "dc02"})
	if err != nil {
		t.Fatal(err)
	}
	line := ev("f", "2026-12-04T05:00:00Z", "host", "a")
	out := rs.Offer(&State{}, line, at("06:00:00"))
	if len(out.Derived) != 1 {
		t.Fatalf("derived %d", len(out.Derived))
	}
	want := `{"ts":"2026-12-04T05:00:00.000Z","src":"alert-dispatch","kind":"burst","host":"dc02","aggregate":"burst","type":"count","count":1,"threshold":1,"window":"5m","group":{},"first_ts":"2026-12-04T05:00:00.000Z","last_ts":"2026-12-04T05:00:00.000Z","last":` + line + `,"b":1,"level":"critical"}`
	if out.Derived[0] != want {
		t.Fatalf("line mismatch\n got %s\nwant %s", out.Derived[0], want)
	}
}

func TestDerivedKeyIsJSON(t *testing.T) {
	rs, err := check([]byte(`[{"type":"count","name":"burst","when":"kind=\"f\"","threshold":1,"window":"5m","emit_fields":{"a\u0001b":1}}]`), Options{Host: "dc02"})
	if err != nil {
		t.Fatal(err)
	}
	out := rs.Offer(&State{}, ev("f", "2026-12-04T05:00:00Z"), at("06:00:00"))
	if len(out.Derived) != 1 {
		t.Fatalf("derived %d", len(out.Derived))
	}
	line := out.Derived[0]
	if !json.Valid([]byte(line)) {
		t.Fatalf("derived line is not valid JSON: %s", line)
	}
	m := mustObj(t, line)
	if num(m, "a\x01b") != 1 {
		t.Fatalf("decoded key missing: %v", m)
	}
}
