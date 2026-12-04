package aggregate

import (
	"bytes"
	"encoding/json"
	"sort"

	"standeside-alert/internal/match"
)

// countState is one count rule's state, stored under State.Rules[name].
type countState struct {
	Def    string                 `json:"def"`
	Groups map[string]*countGroup `json:"groups,omitempty"`
}

// countGroup is one group of a count rule.
type countGroup struct {
	Values   []string        `json:"values,omitempty"` // one per by field, in by order
	Times    []int64         `json:"times"`            // ascending
	Firing   bool            `json:"firing,omitempty"`
	LastEmit int64           `json:"last_emit,omitempty"`
	Last     json.RawMessage `json:"last,omitempty"` // the last alert counted, as written
	Seen     int64           `json:"seen"`           // watermark of the last count, for eviction
}

// offerCount counts a when it matches. matched is whether it did, which is what
// makes a drop rule absorb it; derived is the alerts the count produced.
func (r *rule) offerCount(raw json.RawMessage, a alert, wm int64, host string) (json.RawMessage, bool, []string, []string) {
	if !r.when.Match(a.fields) {
		return raw, false, nil, nil
	}
	cs := decodeCount(raw, r)
	key, values := groupKey(r, a.fields)
	var notes []string
	g := cs.Groups[key]
	if g == nil {
		// Make room before inserting, so the alert just counted is not itself the
		// one dropped, and so it can still fire in this call.
		if len(cs.Groups) >= maxGroups {
			dropOldestGroup(cs.Groups)
			notes = append(notes, r.name+": more than 1000 groups, dropping the oldest")
		}
		g = &countGroup{Values: values}
		cs.Groups[key] = g
	}
	g.Times = insertTime(g.Times, a.at)
	g.Times = dropExpired(g.Times, wm-r.window.Milliseconds())
	g.Times = capTimes(g.Times, timesLimit(r.threshold))
	// A group only leaves "firing" when a window has passed since it last fired
	// and the count has fallen below the threshold. That usually happens at a
	// tick, but a quiet stretch can also end on the next alert, which has to be
	// able to fire again.
	if g.Firing && wm-g.LastEmit >= r.window.Milliseconds() && len(g.Times) < r.threshold {
		g.Firing = false
	}
	g.Last = json.RawMessage(a.line)
	g.Seen = wm

	var derived []string
	if len(g.Times) >= r.threshold && !g.Firing {
		derived = append(derived, r.countAlert(g, a.at, host))
		g.Firing = true
		g.LastEmit = a.at
	}
	return encodeCount(cs), true, derived, notes
}

// tickCount expires old times and, once a window has passed since the last
// emit, repeats or leaves the firing state. Groups are visited in key order.
func (r *rule) tickCount(raw json.RawMessage, wm int64, host string) (json.RawMessage, []string, []string) {
	cs := decodeCount(raw, r)
	if len(cs.Groups) == 0 {
		return encodeCount(cs), nil, nil
	}
	cutoff := wm - r.window.Milliseconds()
	keys := make([]string, 0, len(cs.Groups))
	for k := range cs.Groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var derived []string
	for _, k := range keys {
		g := cs.Groups[k]
		g.Times = dropExpired(g.Times, cutoff)
		if g.Firing && wm-g.LastEmit >= r.window.Milliseconds() {
			if len(g.Times) >= r.threshold {
				g.LastEmit = wm
				if r.repeat {
					derived = append(derived, r.countAlert(g, wm, host))
				}
			} else {
				g.Firing = false
			}
		}
		if len(g.Times) == 0 && !g.Firing {
			delete(cs.Groups, k)
		}
	}
	return encodeCount(cs), derived, nil
}

func (r *rule) countAlert(g *countGroup, at int64, host string) string {
	group := json.RawMessage("{}")
	if len(r.by) > 0 {
		group = groupObject(r.by, g.Values)
	}
	extra := []field{
		{"count", jsonInt(len(g.Times))},
		{"threshold", jsonInt(r.threshold)},
		{"window", jsonString(r.windowStr)},
		{"group", group},
		{"first_ts", jsonString(formatTime(g.Times[0]))},
		{"last_ts", jsonString(formatTime(g.Times[len(g.Times)-1]))},
		{"last", g.Last},
	}
	return r.build(at, host, extra)
}

// groupObject builds {"by[0]": values[0], ...} with keys in by order.
func groupObject(by, values []string) json.RawMessage {
	var b []byte
	b = append(b, '{')
	for i, name := range by {
		if i > 0 {
			b = append(b, ',')
		}
		kb, _ := json.Marshal(name)
		b = append(b, kb...)
		b = append(b, ':')
		v := ""
		if i < len(values) {
			v = values[i]
		}
		vb, _ := json.Marshal(v)
		b = append(b, vb...)
	}
	b = append(b, '}')
	return b
}

const groupSep = "\x1f"

func groupKey(r *rule, fields map[string]any) (string, []string) {
	if len(r.by) == 0 {
		return "", nil
	}
	values := make([]string, len(r.by))
	var b bytes.Buffer
	for i, path := range r.by {
		if i > 0 {
			b.WriteString(groupSep)
		}
		v, ok := match.Lookup(fields, path)
		if ok {
			values[i] = match.Text(v)
		}
		b.WriteString(values[i])
	}
	return b.String(), values
}

// insertTime inserts at into an ascending slice.
func insertTime(times []int64, at int64) []int64 {
	i := sort.Search(len(times), func(i int) bool { return times[i] > at })
	times = append(times, 0)
	copy(times[i+1:], times[i:])
	times[i] = at
	return times
}

// dropExpired removes times at or before cutoff. The slice is ascending.
func dropExpired(times []int64, cutoff int64) []int64 {
	i := sort.Search(len(times), func(i int) bool { return times[i] > cutoff })
	return times[i:]
}

func timesLimit(threshold int) int {
	if threshold > maxTimes {
		return threshold
	}
	return maxTimes
}

func capTimes(times []int64, limit int) []int64 {
	if len(times) > limit {
		return times[len(times)-limit:]
	}
	return times
}

// dropOldestGroup removes the group with the smallest Seen. Ties break by key,
// so the choice does not depend on map iteration order.
func dropOldestGroup(groups map[string]*countGroup) {
	var oldest string
	var seen int64
	first := true
	for k, g := range groups {
		if first || g.Seen < seen || (g.Seen == seen && k < oldest) {
			oldest, seen, first = k, g.Seen, false
		}
	}
	delete(groups, oldest)
}

func decodeCount(raw json.RawMessage, r *rule) *countState {
	cs := &countState{Def: r.def, Groups: map[string]*countGroup{}}
	if len(raw) == 0 {
		return cs
	}
	if err := json.Unmarshal(raw, cs); err != nil || cs.Groups == nil {
		cs.Def = r.def
		if cs.Groups == nil {
			cs.Groups = map[string]*countGroup{}
		}
	}
	return cs
}

func encodeCount(cs *countState) json.RawMessage {
	if len(cs.Groups) == 0 {
		cs.Groups = nil
	}
	b, err := json.Marshal(cs)
	if err != nil {
		return nil
	}
	return b
}
