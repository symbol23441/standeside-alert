package aggregate

import (
	"encoding/json"
	"sort"
	"time"

	"standeside-alert/internal/match"
)

const maxPairRecords = 1000

// pairState is one pair rule's state, stored under State.Rules[name].
type pairState struct {
	Def  string                 `json:"def"`
	Open map[string]*pairRecord `json:"open,omitempty"` // key: the pair key; "" when the rule has no key
}

// pairRecord is one open that has not been closed yet.
type pairRecord struct {
	At       int64           `json:"at"`                 // the open alert's time
	Alert    json.RawMessage `json:"alert"`              // the open alert, as written
	FiredAt  int64           `json:"fired_at,omitempty"` // 0 = not emitted yet
	LastEmit int64           `json:"last_emit,omitempty"`
	Reminder int             `json:"reminder,omitempty"`
}

// offerPair matches close before open, so an alert that fits both is a close.
// A close deletes the record for its key; an open creates one when the key has
// none. Neither produces a derived alert — that waits for the tick.
func (r *rule) offerPair(raw json.RawMessage, a alert, wm int64, host string) (json.RawMessage, bool, []string, []string) {
	if r.close.Match(a.fields) {
		key, ok := r.pairKey(a.fields)
		if !ok {
			return raw, false, nil, nil
		}
		ps := decodePair(raw, r)
		delete(ps.Open, key)
		return encodePair(ps), true, nil, nil
	}
	if r.open.Match(a.fields) {
		key, ok := r.pairKey(a.fields)
		if !ok {
			return raw, false, nil, nil
		}
		ps := decodePair(raw, r)
		var notes []string
		if ps.Open[key] == nil {
			if len(ps.Open) >= maxPairRecords {
				dropOldestPair(ps.Open)
				notes = append(notes, r.name+": more than 1000 open records, dropping the oldest")
			}
			ps.Open[key] = &pairRecord{At: a.at, Alert: json.RawMessage(a.line)}
		}
		return encodePair(ps), true, nil, notes
	}
	return raw, false, nil, nil
}

// tickPair walks the open records in (At, key) order. A record that has already
// fired and waited maxWait is dropped; one that has just passed within fires
// once; one that is due for a reminder fires again.
func (r *rule) tickPair(raw json.RawMessage, wm int64, host string) (json.RawMessage, []string, []string) {
	ps := decodePair(raw, r)
	if len(ps.Open) == 0 {
		return encodePair(ps), nil, nil
	}
	type item struct {
		key string
		rec *pairRecord
	}
	items := make([]item, 0, len(ps.Open))
	for k, rec := range ps.Open {
		items = append(items, item{k, rec})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].rec.At != items[j].rec.At {
			return items[i].rec.At < items[j].rec.At
		}
		return items[i].key < items[j].key
	})
	var derived, notes []string
	within := r.within.Milliseconds()
	maxWait := r.maxWait.Milliseconds()
	repeat := r.repeatEvery.Milliseconds()
	for _, it := range items {
		rec := it.rec
		if rec.FiredAt != 0 && wm-rec.FiredAt >= maxWait {
			delete(ps.Open, it.key)
			notes = append(notes, r.name+": gave up waiting for key "+it.key+" after "+r.maxWaitStr)
			continue
		}
		if rec.FiredAt == 0 && wm >= rec.At+within {
			at := rec.At + within
			derived = append(derived, r.pairAlert(rec, it.key, at, wm, host))
			rec.FiredAt = at
			rec.LastEmit = wm
			continue
		}
		if rec.FiredAt != 0 && repeat > 0 && wm-rec.LastEmit >= repeat {
			rec.Reminder++
			derived = append(derived, r.pairAlert(rec, it.key, wm, wm, host))
			rec.LastEmit = wm
		}
	}
	return encodePair(ps), derived, notes
}

func (r *rule) pairAlert(rec *pairRecord, key string, at, wm int64, host string) string {
	waited := time.Duration(wm-rec.At) * time.Millisecond
	waited -= waited % time.Second
	extra := []field{
		{"key", jsonString(key)},
		{"open_ts", jsonString(formatTime(rec.At))},
		{"within", jsonString(r.withinStr)},
		{"waited", jsonString(waited.String())},
		{"reminder", jsonInt(rec.Reminder)},
		{"open", rec.Alert},
	}
	return r.build(at, host, extra)
}

// pairKey is the key an alert pairs on. With no key configured it is "". With
// one, a missing field means this rule does not handle the alert. A configured
// regex that matches replaces the value with its first capture; otherwise the
// whole value is the key.
func (r *rule) pairKey(fields map[string]any) (string, bool) {
	if r.key == "" {
		return "", true
	}
	v, ok := match.Lookup(fields, r.key)
	if !ok {
		return "", false
	}
	text := match.Text(v)
	if r.keyRe == nil {
		return text, true
	}
	m := r.keyRe.FindStringSubmatch(text)
	if m == nil {
		return text, true
	}
	return m[1], true
}

// dropOldestPair removes the record with the smallest At. Ties break by key, so
// the choice does not depend on map iteration order.
func dropOldestPair(open map[string]*pairRecord) {
	var oldest string
	var at int64
	first := true
	for k, rec := range open {
		if first || rec.At < at || (rec.At == at && k < oldest) {
			oldest, at, first = k, rec.At, false
		}
	}
	delete(open, oldest)
}

func decodePair(raw json.RawMessage, r *rule) *pairState {
	ps := &pairState{Def: r.def, Open: map[string]*pairRecord{}}
	if len(raw) == 0 {
		return ps
	}
	if err := json.Unmarshal(raw, ps); err != nil || ps.Open == nil {
		ps.Def = r.def
		if ps.Open == nil {
			ps.Open = map[string]*pairRecord{}
		}
	}
	return ps
}

func encodePair(ps *pairState) json.RawMessage {
	if len(ps.Open) == 0 {
		ps.Open = nil
	}
	b, err := json.Marshal(ps)
	if err != nil {
		return nil
	}
	return b
}
