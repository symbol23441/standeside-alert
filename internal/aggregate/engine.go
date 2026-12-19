package aggregate

import (
	"encoding/json"
	"time"

	"standeside-alert/internal/match"
)

// alert is one alert as the engine passes it between rules.
type alert struct {
	line   string         // one JSON line
	fields map[string]any // the decoded object
	at     int64          // this alert's time, Unix milliseconds
}

// pending is an alert waiting to be offered to the rules from start onward.
// original is set only for the alert the caller handed to Offer.
type pending struct {
	start    int
	a        alert
	original bool
}

// Offer handles one alert, a single JSON object. now only caps a ts that cannot
// be trusted. A line that is not a JSON object is returned untouched: nothing is
// dropped and nothing is derived.
func (rs *Rules) Offer(st *State, line string, now time.Time) Out {
	fields, err := match.Decode(line)
	if err != nil {
		return Out{}
	}
	if st.Rules == nil {
		st.Rules = map[string]json.RawMessage{}
	}
	at := lineTime(fields, st.Watermark, now)
	if at > st.Watermark {
		st.Watermark = at
	}
	return rs.offerAll(st, []pending{{start: 0, a: alert{line: line, fields: fields, at: at}, original: true}})
}

// Tick is the check at the end of a round. When caughtUp is true the alert file
// was read to its end, and the watermark advances to now. Each rule ticks before
// the rules after it, and a derived alert it produces is offered to those later
// rules before they tick.
func (rs *Rules) Tick(st *State, now time.Time, caughtUp bool) Out {
	if st.Rules == nil {
		st.Rules = map[string]json.RawMessage{}
	}
	if caughtUp {
		if ms := now.UnixMilli(); ms > st.Watermark {
			st.Watermark = ms
		}
	}
	var out Out
	var waiting []pending
	for i := 0; i < len(rs.rules); i++ {
		r := &rs.rules[i]
		// A disabled rule neither ticks nor writes state. The drain below still
		// runs, so alerts produced for the rules after it are not held back.
		if r.enabled {
			raw, derived, notes := rs.tickRule(r, st)
			st.Rules[r.name] = raw
			out.Notes = append(out.Notes, notes...)
			// Produced now, so the rules after i see them before they tick.
			for _, d := range derived {
				waiting = append(waiting, pending{start: i + 1, a: decodeDerived(d, st.Watermark)})
			}
		}
		// Drain what is aimed at rule i+1 or earlier. offerFrom appends alerts
		// aimed further on, which stay for the rules that have not ticked yet.
		var kept []pending
		for n := 0; n < len(waiting); n++ {
			p := waiting[n]
			if p.start > i+1 {
				kept = append(kept, p)
				continue
			}
			out = rs.offerFrom(st, p, &waiting, out)
		}
		waiting = kept
	}
	return out
}

// offerAll offers the original alert and every derived alert it causes.
func (rs *Rules) offerAll(st *State, queue []pending) Out {
	var out Out
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		out = rs.offerFrom(st, p, &queue, out)
	}
	return out
}

// offerFrom runs a through the rules from p.start on. A derived alert is queued
// at the rule after the one that produced it. A disabled rule is passed over:
// it neither matches, nor counts, nor absorbs, nor writes state.
func (rs *Rules) offerFrom(st *State, p pending, queue *[]pending, out Out) Out {
	absorbed := false
	var droppedBy []string
	for i := p.start; i < len(rs.rules); i++ {
		r := &rs.rules[i]
		if !r.enabled {
			continue
		}
		raw, matched, derived, notes := rs.offerRule(r, st.Rules[r.name], p.a, st.Watermark)
		if len(raw) > 0 {
			st.Rules[r.name] = raw
		}
		out.Notes = append(out.Notes, notes...)
		if matched && r.drop {
			absorbed = true
			droppedBy = append(droppedBy, r.name)
		}
		for _, d := range derived {
			*queue = append(*queue, pending{start: i + 1, a: decodeDerived(d, st.Watermark)})
		}
	}
	if p.original {
		out.Drop = absorbed
		out.DroppedBy = droppedBy
	} else if !absorbed {
		out.Derived = append(out.Derived, p.a.line)
		out.DerivedBy = append(out.DerivedBy, rs.rules[p.start-1].name)
	}
	return out
}

func (rs *Rules) offerRule(r *rule, raw json.RawMessage, a alert, wm int64) (json.RawMessage, bool, []string, []string) {
	switch r.typ {
	case "window_burst":
		return r.offerBurst(raw, a, wm)
	case "window_count":
		return r.offerTally(raw, a, rs.loc)
	case "pair":
		return r.offerPair(raw, a, wm)
	default:
		return raw, false, nil, nil
	}
}

func (rs *Rules) tickRule(r *rule, st *State) (json.RawMessage, []string, []string) {
	switch r.typ {
	case "window_burst":
		return r.tickBurst(st.Rules[r.name], st.Watermark)
	case "window_count":
		return r.tickTally(st.Rules[r.name], st.Watermark)
	case "pair":
		return r.tickPair(st.Rules[r.name], st.Watermark)
	default:
		return st.Rules[r.name], nil, nil
	}
}

func decodeDerived(line string, wm int64) alert {
	fields, err := match.Decode(line)
	if err != nil {
		return alert{line: line, at: wm}
	}
	return alert{line: line, fields: fields, at: derivedTime(fields, wm)}
}

// lineTime is the time Offer counts a line at. A ts that is missing, not a
// string, unparseable, or later than now is not trusted: the line takes the
// current watermark, or now when the watermark is still zero.
func lineTime(fields map[string]any, wm int64, now time.Time) int64 {
	if s, ok := fields["ts"].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil && !t.After(now) {
			return t.UnixMilli()
		}
	}
	if wm == 0 {
		return now.UnixMilli()
	}
	return wm
}

// derivedTime reads a derived alert's own ts. The engine just built it, so it
// parses; a failure falls back to the watermark.
func derivedTime(fields map[string]any, wm int64) int64 {
	s, ok := fields["ts"].(string)
	if !ok {
		return wm
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return wm
	}
	return t.UnixMilli()
}
