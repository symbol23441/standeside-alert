package aggregate

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func tallyRules(t *testing.T, extra string) *Rules {
	t.Helper()
	body := `{"type":"window_count","name":"hourly","when":"kind=\"f\""`
	if extra != "" {
		body += "," + extra
	}
	rs, err := check([]byte("[" + body + "}]"))
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func TestWindowCountReportsAtPeriodEnd(t *testing.T) {
	rs := tallyRules(t, `"every":"1h","by":["host"],"original":"keep"`)
	st := &State{}
	for _, ts := range []string{"05:10:00", "05:20:00", "05:59:59"} {
		out := rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), at("05:59:59"))
		if len(out.Derived) != 0 || out.Drop {
			t.Fatalf("offer %s: %+v", ts, out)
		}
	}
	if out := rs.Tick(st, at("05:59:59"), true); len(out.Derived) != 0 {
		t.Fatalf("reported before the hour ended: %v", out.Derived)
	}
	out := rs.Tick(st, at("06:00:30"), true)
	if len(out.Derived) != 1 || out.DerivedBy[0] != "hourly" {
		t.Fatalf("at the hour: %+v", out)
	}
	m := mustObj(t, out.Derived[0])
	if len(m) != 4 || str(m, "kind") != "agg_window_count_alert" || str(m, "ts") != "2026-12-04T06:00:00.000Z" {
		t.Fatalf("top level: %v", m)
	}
	c := obj(m, "window_count")
	if str(c, "rule") != "hourly" || num(c, "total") != 3 || num(c, "threshold") != 1 || str(c, "every") != "1h" {
		t.Fatalf("block: %v", c)
	}
	if str(c, "period_start") != "2026-12-04T05:00:00.000Z" || str(c, "period_end") != "2026-12-04T06:00:00.000Z" {
		t.Fatalf("period %v .. %v", c["period_start"], c["period_end"])
	}
	if str(c, "first_ts") != "2026-12-04T05:10:00.000Z" || str(c, "last_ts") != "2026-12-04T05:59:59.000Z" {
		t.Fatalf("span %v .. %v", c["first_ts"], c["last_ts"])
	}
	if str(obj(c, "group"), "host") != "a" || str(obj(m, "original"), "ts") != "2026-12-04T05:59:59Z" {
		t.Fatalf("group/original: %v", m)
	}
	if out := rs.Tick(st, at("07:00:30"), true); len(out.Derived) != 0 {
		t.Fatalf("an empty hour was reported: %v", out.Derived)
	}
	if len(st.Rules["hourly"]) != 0 {
		var ts tallyState
		mustUnmarshal(t, st.Rules["hourly"], &ts)
		if len(ts.Groups) != 0 {
			t.Fatalf("groups left: %v", ts.Groups)
		}
	}
}

func TestWindowCountOnePerGroup(t *testing.T) {
	rs := tallyRules(t, `"by":["host"]`)
	st := &State{}
	for _, h := range []string{"b", "a", "b"} {
		rs.Offer(st, ev("f", "2026-12-04T05:10:00Z", "host", h), at("05:10:00"))
	}
	out := rs.Tick(st, at("06:00:00"), true)
	if len(out.Derived) != 2 {
		t.Fatalf("derived %d: %v", len(out.Derived), out.Derived)
	}
	a, b := obj(mustObj(t, out.Derived[0]), "window_count"), obj(mustObj(t, out.Derived[1]), "window_count")
	if str(obj(a, "group"), "host") != "a" || num(a, "total") != 1 || str(obj(b, "group"), "host") != "b" || num(b, "total") != 2 {
		t.Fatalf("groups: %v %v", a, b)
	}
}

func TestWindowCountThreshold(t *testing.T) {
	rs := tallyRules(t, `"threshold":3`)
	st := &State{}
	for i := 0; i < 2; i++ {
		rs.Offer(st, ev("f", "2026-12-04T05:10:00Z"), at("05:10:00"))
	}
	if out := rs.Tick(st, at("06:00:00"), true); len(out.Derived) != 0 {
		t.Fatalf("under the threshold was reported: %v", out.Derived)
	}
	for i := 0; i < 3; i++ {
		rs.Offer(st, ev("f", "2026-12-04T06:10:00Z"), at("06:10:00"))
	}
	out := rs.Tick(st, at("07:00:00"), true)
	if len(out.Derived) != 1 || num(obj(mustObj(t, out.Derived[0]), "window_count"), "total") != 3 {
		t.Fatalf("second hour: %v", out.Derived)
	}
}

func TestWindowCountBacklogClosesPeriodsInOrder(t *testing.T) {
	// A backlog: the round is not caught up, so only a later alert closes an hour.
	rs := tallyRules(t, "")
	st := &State{}
	now := at("12:00:00")
	rs.Offer(st, ev("f", "2026-12-04T05:10:00Z"), now)
	rs.Offer(st, ev("f", "2026-12-04T05:20:00Z"), now)
	if out := rs.Tick(st, now, false); len(out.Derived) != 0 {
		t.Fatalf("closed an hour the file may still hold alerts for: %v", out.Derived)
	}
	out := rs.Offer(st, ev("f", "2026-12-04T07:05:00Z"), now)
	if len(out.Derived) != 1 {
		t.Fatalf("later alert did not close 05:00: %+v", out)
	}
	c := obj(mustObj(t, out.Derived[0]), "window_count")
	if num(c, "total") != 2 || str(c, "period_start") != "2026-12-04T05:00:00.000Z" {
		t.Fatalf("closed period: %v", c)
	}
	out = rs.Tick(st, now, true)
	if len(out.Derived) != 1 || str(obj(mustObj(t, out.Derived[0]), "window_count"), "period_start") != "2026-12-04T07:00:00.000Z" {
		t.Fatalf("caught up: %v", out.Derived)
	}
}

func TestWindowCountAlignsInLocation(t *testing.T) {
	loc := time.FixedZone("x", 8*3600)
	// A day in UTC+8 starts at 16:00Z.
	day := 24 * time.Hour
	got := periodStart(time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC).UnixMilli(), day, loc)
	if want := time.Date(2026, 12, 4, 16, 0, 0, 0, time.UTC).UnixMilli(); got != want {
		t.Fatalf("day start %s", formatTime(got))
	}
	got = periodStart(time.Date(2026, 12, 4, 15, 59, 0, 0, time.UTC).UnixMilli(), day, loc)
	if want := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC).UnixMilli(); got != want {
		t.Fatalf("previous day start %s", formatTime(got))
	}
	got = periodStart(time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC).UnixMilli(), day, nil)
	if want := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).UnixMilli(); got != want {
		t.Fatalf("UTC day start %s", formatTime(got))
	}
}

func TestWindowCountDropAndChain(t *testing.T) {
	rules := `[{"type":"window_count","name":"hourly","when":"kind=\"f\"","original":"drop"},` +
		`{"type":"window_burst","name":"many","when":"window_count.rule=\"hourly\"","threshold":1,"original":"keep"}]`
	rs, err := check([]byte(rules))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	if out := rs.Offer(st, ev("f", "2026-12-04T05:10:00Z"), at("05:10:00")); !out.Drop || out.DroppedBy[0] != "hourly" {
		t.Fatalf("original kept: %+v", out)
	}
	out := rs.Tick(st, at("06:00:00"), true)
	if fmt.Sprint(out.DerivedBy) != "[hourly many]" {
		t.Fatalf("chain: %v", out.DerivedBy)
	}
}

func TestWindowCountCaps(t *testing.T) {
	rs := tallyRules(t, `"by":["host"]`)
	st := &State{}
	var notes int
	for i := 0; i <= maxGroups; i++ {
		notes += len(rs.Offer(st, ev("f", "2026-12-04T05:10:00Z", "host", hostName(i)), at("05:10:00")).Notes)
	}
	var ts tallyState
	mustUnmarshal(t, st.Rules["hourly"], &ts)
	if len(ts.Groups) != maxGroups || notes != 1 {
		t.Fatalf("groups %d notes %d", len(ts.Groups), notes)
	}
}

func TestWindowCountConfig(t *testing.T) {
	for _, bad := range []string{
		`"every":"30s"`, `"every":"x"`, `"threshold":0`, `"window":"5m"`, `"every_alert":true`, `"enabled":"yes"`,
	} {
		if _, err := check([]byte(`[{"type":"window_count","name":"a",` + bad + `}]`)); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	rs, err := check([]byte(`[{"type":"window_count","name":"a"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if r := rs.rules[0]; r.every != time.Hour || r.threshold != 1 || !r.drop || !r.enabled {
		t.Fatalf("defaults every=%v threshold=%d drop=%v enabled=%v", r.every, r.threshold, r.drop, r.enabled)
	}
	if _, err := check([]byte(`[{"type":"window_burst","name":"a","every":"1h"}]`)); err == nil {
		t.Fatal("window_burst accepted every")
	}
	if _, err := check([]byte(`[{"type":"count","name":"a"}]`)); err == nil {
		t.Fatal("old type count accepted")
	}
}

func mustUnmarshal(t *testing.T, raw []byte, v any) {
	t.Helper()
	if len(raw) == 0 {
		return
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
}
