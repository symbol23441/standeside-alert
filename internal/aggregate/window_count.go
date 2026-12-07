package aggregate

import (
	"encoding/json"
	"sort"
	"time"
)

// tallyState is one window_count rule's state, stored under State.Rules[name].
type tallyState struct {
	Def    string                 `json:"def"`
	Groups map[string]*tallyGroup `json:"groups,omitempty"`
}

// tallyGroup is what one group counted in the period it is in.
type tallyGroup struct {
	Values []string        `json:"values,omitempty"` // one per by field, in by order
	Period int64           `json:"period"`           // start of the period, Unix ms
	Total  int             `json:"total"`
	First  int64           `json:"first"`
	Last   int64           `json:"last"`
	Alert  json.RawMessage `json:"alert"` // the last alert counted, as written
}

// periodStart is the start of the period at lies in. Periods are every long and
// aligned in loc: with every "1h" they start on the hour there, with "24h" at
// its midnight. nil is UTC.
func periodStart(at int64, every time.Duration, loc *time.Location) int64 {
	var offset int64
	if loc != nil {
		_, sec := time.UnixMilli(at).In(loc).Zone()
		offset = int64(sec) * 1000
	}
	e := every.Milliseconds()
	local := at + offset
	start := local - local%e
	if local < 0 && local%e != 0 {
		start -= e
	}
	return start - offset
}

// offerTally counts a when it matches. An alert in a later period than the one
// its group is in closes that period first, so a backlog is summed period by
// period. An alert older than its group's period is counted in the current one:
// the period it belonged to has already been reported.
func (r *rule) offerTally(raw json.RawMessage, a alert, loc *time.Location) (json.RawMessage, bool, []string, []string) {
	if !r.when.Match(a.fields) {
		return raw, false, nil, nil
	}
	ts := decodeTally(raw, r)
	key, values := groupKey(r, a.fields)
	var derived, notes []string
	g := ts.Groups[key]
	if g != nil && periodStart(a.at, r.every, loc) > g.Period {
		if g.Total >= r.threshold {
			derived = append(derived, r.tallyAlert(g))
		}
		delete(ts.Groups, key)
		g = nil
	}
	if g == nil {
		if len(ts.Groups) >= maxGroups {
			dropOldestTally(ts.Groups)
			notes = append(notes, r.name+": more than 1000 groups, dropping the oldest")
		}
		g = &tallyGroup{Values: values, Period: periodStart(a.at, r.every, loc), First: a.at, Last: a.at}
		ts.Groups[key] = g
	}
	g.Total++
	if a.at < g.First {
		g.First = a.at
	}
	if a.at > g.Last {
		g.Last = a.at
	}
	g.Alert = json.RawMessage(a.line)
	return encodeTally(ts), true, derived, notes
}

// tickTally reports every group whose period has ended and forgets it. A group
// that stayed under the threshold is forgotten without a word. Groups are
// visited in key order.
func (r *rule) tickTally(raw json.RawMessage, wm int64) (json.RawMessage, []string, []string) {
	ts := decodeTally(raw, r)
	keys := make([]string, 0, len(ts.Groups))
	for k := range ts.Groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var derived []string
	for _, k := range keys {
		g := ts.Groups[k]
		if wm < g.Period+r.every.Milliseconds() {
			continue
		}
		if g.Total >= r.threshold {
			derived = append(derived, r.tallyAlert(g))
		}
		delete(ts.Groups, k)
	}
	return encodeTally(ts), derived, nil
}

// tallyAlert is the derived alert for a finished period. Its ts is the moment
// the period ended.
func (r *rule) tallyAlert(g *tallyGroup) string {
	group := json.RawMessage("{}")
	if len(r.by) > 0 {
		group = groupObject(r.by, g.Values)
	}
	end := g.Period + r.every.Milliseconds()
	block := []field{
		{"rule", jsonString(r.name)},
		{"total", jsonInt(g.Total)},
		{"threshold", jsonInt(r.threshold)},
		{"every", jsonString(r.everyStr)},
		{"group", group},
		{"period_start", jsonString(formatTime(g.Period))},
		{"period_end", jsonString(formatTime(end))},
		{"first_ts", jsonString(formatTime(g.First))},
		{"last_ts", jsonString(formatTime(g.Last))},
	}
	return r.build(end, block, g.Alert)
}

// dropOldestTally removes the group whose period started first. Ties break by
// key, so the choice does not depend on map iteration order.
func dropOldestTally(groups map[string]*tallyGroup) {
	var oldest string
	var period int64
	first := true
	for k, g := range groups {
		if first || g.Period < period || (g.Period == period && k < oldest) {
			oldest, period, first = k, g.Period, false
		}
	}
	delete(groups, oldest)
}

func decodeTally(raw json.RawMessage, r *rule) *tallyState {
	ts := &tallyState{Def: r.def, Groups: map[string]*tallyGroup{}}
	if len(raw) == 0 {
		return ts
	}
	if err := json.Unmarshal(raw, ts); err != nil || ts.Groups == nil {
		ts.Def = r.def
		ts.Groups = map[string]*tallyGroup{}
	}
	return ts
}

func encodeTally(ts *tallyState) json.RawMessage {
	if len(ts.Groups) == 0 {
		ts.Groups = nil
	}
	b, err := json.Marshal(ts)
	if err != nil {
		return nil
	}
	return b
}
