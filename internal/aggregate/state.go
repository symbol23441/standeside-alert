package aggregate

import "encoding/json"

// State is every piece of aggregate state the dispatcher stores. The zero value
// is ready to use.
type State struct {
	Watermark int64                      `json:"watermark"` // Unix milliseconds
	Rules     map[string]json.RawMessage `json:"rules,omitempty"`
}

// Out is what one Offer or Tick produced.
type Out struct {
	Drop      bool     // the original alert goes to no channel (always false for Tick)
	DroppedBy []string // names of the rules that absorbed the original, in rule order
	Derived   []string // derived alerts to send, one JSON line each, in send order
	DerivedBy []string // same length as Derived: the rule that produced each line
	Notes     []string // lines to log (state reset, a cap reached, a max_wait drop)
}

const (
	maxGroups = 1000
	maxTimes  = 1000
)

// Prepare runs once at the start of a round: it drops state for rules that are
// gone, and resets a rule whose definition changed or whose state will not decode.
func (rs *Rules) Prepare(st *State) []string {
	if st.Rules == nil {
		st.Rules = map[string]json.RawMessage{}
	}
	byName := map[string]*rule{}
	for i := range rs.rules {
		byName[rs.rules[i].name] = &rs.rules[i]
	}
	var notes []string
	for name, raw := range st.Rules {
		r, ok := byName[name]
		if !ok {
			delete(st.Rules, name)
			continue
		}
		note, drop := stateUnusable(r, raw)
		if drop {
			delete(st.Rules, name)
			notes = append(notes, note)
		}
	}
	return notes
}

// stateUnusable reports whether raw cannot be kept for r, and the note to log.
func stateUnusable(r *rule, raw json.RawMessage) (string, bool) {
	switch r.typ {
	case "window_count":
		var ts tallyState
		if err := json.Unmarshal(raw, &ts); err != nil {
			return r.name + ": state unreadable, reset", true
		}
		if ts.Def != r.def {
			return r.name + ": definition changed, state reset", true
		}
		return "", false
	case "window_burst":
		var cs burstState
		if err := json.Unmarshal(raw, &cs); err != nil {
			return r.name + ": state unreadable, reset", true
		}
		if cs.Def != r.def {
			return r.name + ": definition changed, state reset", true
		}
		return "", false
	case "pair":
		var ps pairState
		if err := json.Unmarshal(raw, &ps); err != nil {
			return r.name + ": state unreadable, reset", true
		}
		if ps.Def != r.def {
			return r.name + ": definition changed, state reset", true
		}
		return "", false
	default:
		if !json.Valid(raw) {
			return r.name + ": state unreadable, reset", true
		}
		return "", false
	}
}
