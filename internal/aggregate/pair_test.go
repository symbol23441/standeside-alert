package aggregate

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// day3 parses "07:26:51.705" as a UTC moment on 2026-12-03, the day the pair
// examples in the issue use.
func day3(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, "2026-12-03T"+s+"Z")
	if err != nil {
		panic(err)
	}
	return t
}

const pairRule = `{"type":"pair","name":"ws_down","open":"kind=\"ws_closed\"","close":"kind=\"ws_reconnected\"","key":"conn","key_regex":"^(.*)#\\d+$","within":"5s"}`

func pairRules(t *testing.T, extra string) *Rules {
	t.Helper()
	return pairRulesNamed(t, pairRule, extra)
}

// pairRulesNamed loads one pair rule, splicing extra fields in before the
// closing brace so a test can override within, repeat, max_wait or original.
func pairRulesNamed(t *testing.T, body, extra string) *Rules {
	t.Helper()
	if extra != "" {
		body = body[:len(body)-1] + "," + extra + "}"
	}
	rs, err := check([]byte("["+body+"]"), Options{Host: "dc02"})
	if err != nil {
		t.Fatalf("rules: %v", err)
	}
	return rs
}

func pairStateOf(t *testing.T, st *State, name string) pairState {
	t.Helper()
	var ps pairState
	raw := st.Rules[name]
	if len(raw) == 0 {
		return ps
	}
	if err := json.Unmarshal(raw, &ps); err != nil {
		t.Fatalf("pair state: %v\n%s", err, raw)
	}
	return ps
}

// The two real alerts from the problem statement, shortened to the fields the
// pair rule reads. The conn values are the ones the issue names.
const (
	wsClosed = `{"ts":"2026-12-03T07:26:51.705Z","kind":"ws_closed","conn":"c-00#3"}`
	wsReconn = `{"ts":"2026-12-03T07:26:52.155Z","kind":"ws_reconnected","conn":"c-00#4"}`
)

func TestPairClosedInTimeIsSilent(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	now := day3("08:00:00")
	for _, line := range []string{wsClosed, wsReconn} {
		out := rs.Offer(st, line, now)
		if len(out.Derived) != 0 {
			t.Fatalf("offer derived %v", out.Derived)
		}
	}
	out := rs.Tick(st, day3("07:27:00"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("tick derived %v", out.Derived)
	}
	if n := len(pairStateOf(t, st, "ws_down").Open); n != 0 {
		t.Fatalf("records left: %d", n)
	}
}

func TestPairClosedAcrossRuns(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	closed := `{"ts":"2026-12-03T07:26:59.900Z","kind":"ws_closed","conn":"c-00#3"}`
	out := rs.Offer(st, closed, day3("07:27:00"))
	if len(out.Derived) != 0 {
		t.Fatalf("offer derived %v", out.Derived)
	}
	out = rs.Tick(st, day3("07:27:00"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("first tick derived %v", out.Derived)
	}
	if _, ok := pairStateOf(t, st, "ws_down").Open["c-00"]; !ok {
		t.Fatal("record gone before the reconnect arrived")
	}
	reconn := `{"ts":"2026-12-03T07:27:00.300Z","kind":"ws_reconnected","conn":"c-00#4"}`
	out = rs.Offer(st, reconn, day3("07:28:00"))
	if len(out.Derived) != 0 {
		t.Fatalf("reconnect derived %v", out.Derived)
	}
	out = rs.Tick(st, day3("07:28:00"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("second tick derived %v", out.Derived)
	}
	if n := len(pairStateOf(t, st, "ws_down").Open); n != 0 {
		t.Fatalf("records left: %d", n)
	}
}

func TestPairTimesOut(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	rs.Offer(st, wsClosed, day3("07:27:00"))
	out := rs.Tick(st, day3("07:27:00"), true)
	if len(out.Derived) != 1 {
		t.Fatalf("derived %d, want 1: %+v", len(out.Derived), out)
	}
	m := mustObj(t, out.Derived[0])
	if str(m, "kind") != "ws_down" || str(m, "type") != "pair" || str(m, "key") != "c-00" {
		t.Fatalf("identity: %v", m)
	}
	if str(m, "open_ts") != "2026-12-03T07:26:51.705Z" || str(m, "ts") != "2026-12-03T07:26:56.705Z" {
		t.Fatalf("times open_ts=%v ts=%v", m["open_ts"], m["ts"])
	}
	if str(m, "within") != "5s" || str(m, "waited") != "8s" || num(m, "reminder") != 0 {
		t.Fatalf("within=%v waited=%v reminder=%v", m["within"], m["waited"], m["reminder"])
	}
	open, _ := m["open"].(map[string]any)
	if str(open, "kind") != "ws_closed" || str(open, "conn") != "c-00#3" || str(open, "ts") != "2026-12-03T07:26:51.705Z" {
		t.Fatalf("open = %v", open)
	}
	out = rs.Tick(st, day3("07:28:00"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("next tick derived %v", out.Derived)
	}
}

func TestPairReminds(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	rs.Offer(st, wsClosed, day3("07:27:00"))
	first := rs.Tick(st, day3("07:27:00"), true)
	if len(first.Derived) != 1 {
		t.Fatalf("timeout derived %d", len(first.Derived))
	}
	var got []string
	for minute := 28; minute <= 50; minute++ {
		ts := day3(fmt.Sprintf("07:%02d:00", minute))
		if minute == 50 {
			out := rs.Offer(st, `{"ts":"2026-12-03T07:50:00.000Z","kind":"ws_reconnected","conn":"c-00#9"}`, ts)
			if len(out.Derived) != 0 {
				t.Fatalf("reconnect derived %v", out.Derived)
			}
		}
		out := rs.Tick(st, ts, true)
		if len(out.Derived) != 0 {
			got = append(got, fmt.Sprintf("%02d:%s", minute, out.Derived[0]))
		}
	}
	if len(got) != 2 {
		t.Fatalf("reminders %d, want 2: %v", len(got), got)
	}
	m1 := mustObj(t, got[0][3:])
	if num(m1, "reminder") != 1 || str(m1, "ts") != "2026-12-03T07:37:00.000Z" || str(m1, "waited") != "10m8s" {
		t.Fatalf("first reminder reminder=%v ts=%v waited=%v", m1["reminder"], m1["ts"], m1["waited"])
	}
	m2 := mustObj(t, got[1][3:])
	if num(m2, "reminder") != 2 {
		t.Fatalf("second reminder %v", m2["reminder"])
	}
	if n := len(pairStateOf(t, st, "ws_down").Open); n != 0 {
		t.Fatalf("records left after reconnect: %d", n)
	}
}

func TestPairRepeatZero(t *testing.T) {
	rs := pairRules(t, `"repeat":"0"`)
	st := &State{}
	rs.Offer(st, wsClosed, day3("07:27:00"))
	out := rs.Tick(st, day3("07:27:00"), true)
	if len(out.Derived) != 1 {
		t.Fatalf("timeout derived %d", len(out.Derived))
	}
	out = rs.Tick(st, day3("07:37:00"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("repeat=0 reminded: %v", out.Derived)
	}
	out = rs.Tick(st, day3("08:00:00"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("repeat=0 reminded later: %v", out.Derived)
	}
}

func TestPairMaxWait(t *testing.T) {
	rs := pairRules(t, `"max_wait":"1h"`)
	st := &State{}
	rs.Offer(st, wsClosed, day3("07:27:00"))
	out := rs.Tick(st, day3("07:27:00"), true)
	if len(out.Derived) != 1 {
		t.Fatalf("timeout derived %d", len(out.Derived))
	}
	// FiredAt is the open plus within, 07:26:56.705. An hour later the record is
	// dropped and nothing is emitted, even though a reminder would also be due.
	out = rs.Tick(st, day3("08:26:56.705"), true)
	if len(out.Derived) != 0 {
		t.Fatalf("max_wait tick derived %v", out.Derived)
	}
	if n := len(pairStateOf(t, st, "ws_down").Open); n != 0 {
		t.Fatalf("records left: %d", n)
	}
	if len(out.Notes) != 1 || out.Notes[0] != "ws_down: gave up waiting for key c-00 after 1h" {
		t.Fatalf("notes %v", out.Notes)
	}
}

func TestPairKey(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	now := day3("07:01:00")
	for _, line := range []string{
		`{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed","conn":"a#1"}`,
		`{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed","conn":"b#1"}`,
		`{"ts":"2026-12-03T07:00:01.000Z","kind":"ws_reconnected","conn":"a#2"}`,
	} {
		rs.Offer(st, line, now)
	}
	out := rs.Tick(st, day3("07:01:00"), true)
	if len(out.Derived) != 1 || str(mustObj(t, out.Derived[0]), "key") != "b" {
		t.Fatalf("derived %v", out.Derived)
	}

	drop := pairRules(t, `"original":"drop"`)
	st = &State{}
	out = drop.Offer(st, `{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed"}`, now)
	if out.Drop {
		t.Fatalf("missing conn was dropped: %+v", out)
	}
	if n := len(pairStateOf(t, st, "ws_down").Open); n != 0 {
		t.Fatalf("missing conn built a record: %d", n)
	}

	st = &State{}
	rs.Offer(st, `{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed","conn":"plain"}`, now)
	if _, ok := pairStateOf(t, st, "ws_down").Open["plain"]; !ok {
		t.Fatalf("plain key not stored: %s", st.Rules["ws_down"])
	}

	nokey, err := check([]byte(`[{"type":"pair","name":"one","open":"kind=\"ws_closed\"","close":"kind=\"ws_reconnected\"","within":"5s"}]`), Options{Host: "dc02"})
	if err != nil {
		t.Fatal(err)
	}
	st = &State{}
	nokey.Offer(st, `{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed"}`, now)
	first := pairStateOf(t, st, "one").Open[""]
	if first == nil {
		t.Fatal("no record without a key")
	}
	nokey.Offer(st, `{"ts":"2026-12-03T07:00:03.000Z","kind":"ws_closed"}`, now)
	second := pairStateOf(t, st, "one").Open[""]
	if second == nil || second.At != first.At {
		t.Fatalf("second open reset the record: %+v", second)
	}
	nokey.Offer(st, `{"ts":"2026-12-03T07:00:04.000Z","kind":"ws_reconnected"}`, now)
	if n := len(pairStateOf(t, st, "one").Open); n != 0 {
		t.Fatalf("reconnect left %d records", n)
	}
}

func TestPairDuplicateOpenKeepsFirst(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	rs.Offer(st, `{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed","conn":"c-00#1"}`, day3("07:01:00"))
	rs.Offer(st, `{"ts":"2026-12-03T07:00:03.000Z","kind":"ws_closed","conn":"c-00#2"}`, day3("07:01:00"))
	out := rs.Tick(st, day3("07:00:06"), true)
	if len(out.Derived) != 1 {
		t.Fatalf("derived %d", len(out.Derived))
	}
	if got := str(mustObj(t, out.Derived[0]), "open_ts"); got != "2026-12-03T07:00:00.000Z" {
		t.Fatalf("open_ts = %s", got)
	}
}

func TestPairCloseWinsWhenBothMatch(t *testing.T) {
	body := `{"type":"pair","name":"both","open":"kind=\"ws_closed\"","close":"kind=\"ws_closed\"","within":"5s"}`
	rs, err := check([]byte("["+body+"]"), Options{Host: "dc02"})
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	for i := 0; i < 3; i++ {
		ts := day3("07:00:00").Add(time.Duration(i) * time.Minute)
		out := rs.Offer(st, ev("ws_closed", ts.UTC().Format(time.RFC3339Nano)), day3("08:00:00"))
		if len(out.Derived) != 0 {
			t.Fatalf("offer %d derived %v", i, out.Derived)
		}
		out = rs.Tick(st, ts.Add(time.Minute), true)
		if len(out.Derived) != 0 {
			t.Fatalf("tick %d derived %v", i, out.Derived)
		}
	}
	if n := len(pairStateOf(t, st, "both").Open); n != 0 {
		t.Fatalf("records left: %d", n)
	}
}

func TestPairDropOriginal(t *testing.T) {
	rs := pairRules(t, `"original":"drop"`)
	st := &State{}
	now := day3("07:27:00")
	closed := rs.Offer(st, wsClosed, now)
	if !closed.Drop || len(closed.DroppedBy) != 1 || closed.DroppedBy[0] != "ws_down" {
		t.Fatalf("closed drop=%v by=%v", closed.Drop, closed.DroppedBy)
	}
	reconn := rs.Offer(st, wsReconn, now)
	if !reconn.Drop || len(reconn.DroppedBy) != 1 || reconn.DroppedBy[0] != "ws_down" {
		t.Fatalf("reconnected drop=%v by=%v", reconn.Drop, reconn.DroppedBy)
	}
}

func TestPairNotCaughtUpDoesNotTimeOut(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	rs.Offer(st, `{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed","conn":"c-00#1"}`, day3("08:00:00"))
	out := rs.Tick(st, day3("08:00:00"), false)
	if len(out.Derived) != 0 {
		t.Fatalf("caughtUp=false derived %v", out.Derived)
	}
	if st.Watermark != day3("07:00:00").UnixMilli() {
		t.Fatalf("watermark %d, want the open's time", st.Watermark)
	}
}

func TestPairCaps(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	now := day3("08:00:00")
	var notes []string
	for i := 0; i < 1001; i++ {
		line := fmt.Sprintf(`{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed","conn":"k%04d#1"}`, i)
		out := rs.Offer(st, line, now)
		notes = append(notes, out.Notes...)
	}
	ps := pairStateOf(t, st, "ws_down")
	if len(ps.Open) != 1000 {
		t.Fatalf("records = %d, want 1000", len(ps.Open))
	}
	if len(notes) == 0 {
		t.Fatal("expected a note when dropping the oldest record")
	}
}

func TestPairThenCount(t *testing.T) {
	pair := pairRule
	count := `{"type":"count","name":"ws_down_many","when":"kind=\"ws_down\"","window":"5m","threshold":3}`
	rs, err := check([]byte("["+pair+","+count+"]"), Options{Host: "dc02"})
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	now := day3("07:01:00")
	for _, conn := range []string{"a#1", "b#1", "c#1"} {
		line := `{"ts":"2026-12-03T07:00:00.000Z","kind":"ws_closed","conn":"` + conn + `"}`
		out := rs.Offer(st, line, now)
		if len(out.Derived) != 0 {
			t.Fatalf("offer %s derived %v", conn, out.Derived)
		}
	}
	out := rs.Tick(st, now, true)
	if len(out.Derived) != 4 || len(out.DerivedBy) != 4 {
		t.Fatalf("derived %d by %v", len(out.Derived), out.DerivedBy)
	}
	for i := 0; i < 3; i++ {
		if out.DerivedBy[i] != "ws_down" || str(mustObj(t, out.Derived[i]), "kind") != "ws_down" {
			t.Fatalf("derived %d by %s: %s", i, out.DerivedBy[i], out.Derived[i])
		}
	}
	keys := []string{
		str(mustObj(t, out.Derived[0]), "key"),
		str(mustObj(t, out.Derived[1]), "key"),
		str(mustObj(t, out.Derived[2]), "key"),
	}
	if keys[0] != "a" || keys[1] != "b" || keys[2] != "c" {
		t.Fatalf("keys %v, want a b c", keys)
	}
	many := mustObj(t, out.Derived[3])
	if out.DerivedBy[3] != "ws_down_many" || str(many, "kind") != "ws_down_many" || num(many, "count") != 3 {
		t.Fatalf("count derived by %s: %s", out.DerivedBy[3], out.Derived[3])
	}
}

func TestPairPrepareResetsChangedDefinition(t *testing.T) {
	rs := pairRules(t, "")
	st := &State{}
	rs.Offer(st, wsClosed, day3("07:27:00"))
	if st.Rules["ws_down"] == nil {
		t.Fatal("no state after the open")
	}
	kept := append([]byte(nil), st.Rules["ws_down"]...)

	if notes := rs.Prepare(st); len(notes) != 0 || string(st.Rules["ws_down"]) != string(kept) {
		t.Fatalf("same definition notes=%v state=%s", notes, st.Rules["ws_down"])
	}

	changed := pairRules(t, `"within":"10s"`)
	notes := changed.Prepare(st)
	if st.Rules["ws_down"] != nil {
		t.Fatalf("changed definition kept state %s", st.Rules["ws_down"])
	}
	if len(notes) != 1 || notes[0] != "ws_down: definition changed, state reset" {
		t.Fatalf("notes %v", notes)
	}

	st.Rules["ws_down"] = json.RawMessage(`"garbage"`)
	notes = rs.Prepare(st)
	if st.Rules["ws_down"] != nil || len(notes) != 1 || notes[0] != "ws_down: state unreadable, reset" {
		t.Fatalf("garbage kept=%s notes=%v", st.Rules["ws_down"], notes)
	}
}
