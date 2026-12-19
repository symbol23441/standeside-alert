package aggregate

import (
	"fmt"
	"testing"
	"time"
)

// clock is the controllable clock the lifecycle tests step forward. Nothing in
// the package reads a real clock: every Offer and Tick takes its moment, and
// these tests walk it the way a dispatcher scan does — a few seconds at a
// time, ticking with caughtUp even when no line arrived.
type clock struct {
	t time.Time
}

func newClock(s string) *clock {
	return &clock{t: at(s)}
}

func (c *clock) now() time.Time {
	return c.t
}

// step moves the clock forward without any new alert.
func (c *clock) step(d time.Duration) {
	c.t = c.t.Add(d)
}

// tick is one idle end-of-round check at the current moment: no new line, the
// file read to its end.
func tick(rs *Rules, st *State, c *clock) Out {
	return rs.Tick(st, c.now(), true)
}

// hhmmss is how the lifecycle tests name a moment of the current day.
func hhmmss(c *clock) string {
	return c.now().UTC().Format("15:04:05")
}

func TestIdleTickTimesOutPair(t *testing.T) {
	rs := pairRules(t, `"within":"30s","repeat":"1m","max_wait":"5m","original":"keep"`)
	st := &State{}
	c := newClock("07:00:00")
	rs.Offer(st, `{"ts":"2026-12-04T07:00:00Z","kind":"ws_closed","conn":"c-00#1"}`, c.now())

	// The scan at exactly open+within reports the pair; the scans before it
	// say nothing, all with no new line anywhere.
	for i := 1; i <= 2; i++ {
		c.step(10 * time.Second)
		if out := tick(rs, st, c); len(out.Derived) != 0 {
			t.Fatalf("tick %s derived %v", hhmmss(c), out.Derived)
		}
	}
	c.step(10 * time.Second)
	out := tick(rs, st, c)
	if len(out.Derived) != 1 || out.DerivedBy[0] != "ws_down" {
		t.Fatalf("timeout tick %s: %+v", hhmmss(c), out)
	}
	m := mustObj(t, out.Derived[0])
	if str(m, "ts") != "2026-12-04T07:00:30.000Z" || str(obj(m, "pair"), "waited") != "30s" || num(obj(m, "pair"), "reminder") != 0 {
		t.Fatalf("pair alert: %v", m)
	}

	// Reminders land one repeat apart, still idle; the scans between them are
	// quiet. After max_wait the record is given up with a note.
	wantReminder := map[string]int{"07:01:30": 1, "07:02:30": 2, "07:03:30": 3, "07:04:30": 4}
	giveUp := "07:05:30"
	for i := 0; i < 36; i++ {
		c.step(10 * time.Second)
		key := hhmmss(c)
		out := tick(rs, st, c)
		if key == giveUp {
			if len(out.Derived) != 0 || len(out.Notes) != 1 || out.Notes[0] != "ws_down: gave up waiting for key c-00 after 5m" {
				t.Fatalf("give-up %s: %+v", key, out)
			}
			if n := len(pairStateOf(t, st, "ws_down").Open); n != 0 {
				t.Fatalf("records left after max_wait: %d", n)
			}
			continue
		}
		if n, ok := wantReminder[key]; ok {
			if len(out.Derived) != 1 || str(mustObj(t, out.Derived[0]), "ts") != "2026-12-04T"+key+".000Z" {
				t.Fatalf("reminder %d at %s: %+v", n, key, out.Derived)
			}
			if num(obj(mustObj(t, out.Derived[0]), "pair"), "reminder") != float64(n) {
				t.Fatalf("reminder number at %s: %v", key, out.Derived[0])
			}
			continue
		}
		if len(out.Derived) != 0 || len(out.Notes) != 0 {
			t.Fatalf("tick %s: %+v", key, out)
		}
	}
	// After the give-up the rule stays quiet.
	out = tick(rs, st, c)
	if len(out.Derived) != 0 || len(out.Notes) != 0 {
		t.Fatalf("tick after give-up: %+v", out)
	}
}

func TestIdleTickExpiresWindowAndRearms(t *testing.T) {
	rs := burstRules(t, `"original":"keep"`)
	st := &State{}
	c := newClock("05:05:00")
	// Three alerts inside a minute reach the threshold; the three after it are
	// silent while the group fires and keep the count over the threshold.
	for i, ts := range []string{"05:03:40", "05:03:50", "05:04:00", "05:04:10", "05:04:20", "05:04:30"} {
		out := rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), c.now())
		want := 0
		if i == 2 {
			want = 1
		}
		if len(out.Derived) != want {
			t.Fatalf("offer %s derived %d, want %d", ts, len(out.Derived), want)
		}
	}

	// Idle scans through the next three minutes: quiet.
	for i := 0; i < 3; i++ {
		c.step(time.Minute)
		if out := tick(rs, st, c); len(out.Derived) != 0 {
			t.Fatalf("tick +%dm derived %v", i+1, out.Derived)
		}
	}
	// The scan one window after the fire reminds once.
	c.step(time.Minute) // 05:09
	out := tick(rs, st, c)
	if len(out.Derived) != 1 || out.DerivedBy[0] != "burst" {
		t.Fatalf("reminder tick: %+v", out)
	}
	if str(mustObj(t, out.Derived[0]), "ts") != "2026-12-04T05:09:00.000Z" {
		t.Fatalf("reminder ts: %v", out.Derived[0])
	}

	// With nothing new the count falls under the threshold: the 05:14 scan
	// leaves the firing state and the group is gone.
	for i := 0; i < 5; i++ {
		c.step(time.Minute)
		if out := tick(rs, st, c); len(out.Derived) != 0 {
			t.Fatalf("tick +%dm derived %v", i+1, out.Derived)
		}
	}
	var cs burstState
	mustUnmarshal(t, st.Rules["burst"], &cs)
	if len(cs.Groups) != 0 {
		t.Fatalf("groups after quiet: %v", cs.Groups)
	}

	// From zero again: the third alert of a fresh burst fires.
	c.step(8 * time.Minute) // 05:22
	for i, ts := range []string{"05:20:00", "05:21:00", "05:22:00"} {
		out := rs.Offer(st, ev("f", "2026-12-04T"+ts+"Z", "host", "a"), c.now())
		want := 0
		if i == 2 {
			want = 1
		}
		if len(out.Derived) != want {
			t.Fatalf("re-arm %s derived %d, want %d", ts, len(out.Derived), want)
		}
	}
}

func TestIdleTickClosesPeriod(t *testing.T) {
	rs := tallyRules(t, `"every":"1h","original":"keep"`)
	st := &State{}
	c := newClock("05:15:00")
	rs.Offer(st, ev("f", "2026-12-04T05:10:00Z"), c.now())
	rs.Offer(st, ev("f", "2026-12-04T05:20:00Z"), c.now())

	// Idle scans through the rest of the hour: nothing until it has ended.
	for i := 0; i < 4; i++ {
		c.step(10 * time.Minute)
		if out := tick(rs, st, c); len(out.Derived) != 0 {
			t.Fatalf("tick +%dm derived %v", (i+1)*10, out.Derived)
		}
	}
	// The first scan past the hour reports the finished period once.
	c.step(10 * time.Minute) // 06:05
	out := tick(rs, st, c)
	if len(out.Derived) != 1 || out.DerivedBy[0] != "hourly" {
		t.Fatalf("period end: %+v", out)
	}
	m := mustObj(t, out.Derived[0])
	tc := obj(m, "window_count")
	if str(m, "ts") != "2026-12-04T06:00:00.000Z" || num(tc, "total") != 2 || str(tc, "period_start") != "2026-12-04T05:00:00.000Z" || str(tc, "period_end") != "2026-12-04T06:00:00.000Z" {
		t.Fatalf("period block: %v", m)
	}
	// Quiet afterwards; a period with no alerts reports nothing and is
	// forgotten without a word.
	for i := 0; i < 6; i++ {
		c.step(10 * time.Minute)
		if out := tick(rs, st, c); len(out.Derived) != 0 {
			t.Fatalf("quiet tick +%dm derived %v", (i+1)*10, out.Derived)
		}
	}
	c.step(10 * time.Minute) // 07:15
	rs.Offer(st, ev("f", "2026-12-04T07:10:00Z"), c.now())
	c.step(time.Hour) // 08:15, past 07:00+1h
	out = tick(rs, st, c)
	if len(out.Derived) != 1 || num(obj(mustObj(t, out.Derived[0]), "window_count"), "total") != 1 {
		t.Fatalf("second period: %+v", out.Derived)
	}
}

func TestIdleTickRunsAllRulesTogether(t *testing.T) {
	rules := `[` +
		`{"type":"window_burst","name":"f_burst","when":"kind=\"f\"","threshold":3,"original":"keep"},` +
		`{"type":"window_count","name":"g_tally","when":"kind=\"g\"","every":"1m","original":"keep"},` +
		`{"type":"pair","name":"o_pair","open":"kind=\"o\"","close":"kind=\"c\"","within":"30s","original":"keep"}` +
		`]`
	rs, err := check([]byte(rules))
	if err != nil {
		t.Fatal(err)
	}
	st := &State{}
	c := newClock("05:00:30")
	for _, line := range []string{
		ev("f", "2026-12-04T05:00:00Z"),
		ev("g", "2026-12-04T05:00:10Z"),
		ev("o", "2026-12-04T05:00:30Z"),
		ev("f", "2026-12-04T05:00:20Z"),
	} {
		if out := rs.Offer(st, line, c.now()); len(out.Derived) != 0 || out.Drop {
			t.Fatalf("offer derived %v drop %v", out.Derived, out.Drop)
		}
	}
	// One idle minute later the same scan reports the finished period and the
	// timed-out pair, in rule order, with no new line anywhere.
	c.step(30 * time.Second)
	out := tick(rs, st, c)
	if len(out.Derived) != 2 || fmt.Sprint(out.DerivedBy) != "[g_tally o_pair]" {
		t.Fatalf("idle tick: %+v", out)
	}
	if str(mustObj(t, out.Derived[0]), "kind") != "agg_window_count_alert" || str(mustObj(t, out.Derived[1]), "kind") != "agg_pair_alert" {
		t.Fatalf("kinds: %v %v", out.Derived[0], out.Derived[1])
	}
	// The pair's derived alert is offered to the later rules only, so it
	// neither reopens o_pair nor counts into the others.
	c.step(time.Minute)
	if out := tick(rs, st, c); len(out.Derived) != 0 {
		t.Fatalf("chain tick derived %v", out.Derived)
	}
}
