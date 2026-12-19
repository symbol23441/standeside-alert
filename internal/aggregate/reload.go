package aggregate

// This file holds the API a hot reload and a restore are built on. The
// dispatcher re-reads the rules file every scan, but the file rarely changes,
// and a swap that changes nothing must not log or churn. The flow, on both a
// reload and a restore of an older config:
//
//	data, err := os.ReadFile(path)   // unchanged bytes: nothing to do
//	next, err := aggregate.Parse(data, loc) // a broken file: keep the old set
//	if !current.Equal(next) {
//		current = next
//		current.Prepare(st) // resets gone, disabled and changed rules only
//	}
//
// Parse reports the whole file or nothing, so a bad edit never half-lands and
// the previous set stays in use. Prepare reconciles the saved state with the
// new set by unique name plus full content, so rules the swap did not touch
// keep counting.

// Equal reports whether other carries the same rules as rs: the same number of
// rules, and at every position the same name and the same full definition, as
// each rule's canonical def records it. Whitespace, key order and an explicit
// "enabled": true do not count. A rename, a reorder, any edited field and any
// enable-disable flip do: each of those changes what the engine does or which
// state a rule owns. A nil set equals one with no rules.
func (rs *Rules) Equal(other *Rules) bool {
	if rs.Len() != other.Len() {
		return false
	}
	if rs == nil || other == nil {
		return true // the lengths matched and one side is nil: both are empty
	}
	if (rs.loc == nil) != (other.loc == nil) {
		return false // window_count periods align differently
	}
	if rs.loc != nil && rs.loc.String() != other.loc.String() {
		return false
	}
	for i := range rs.rules {
		if rs.rules[i].name != other.rules[i].name || rs.rules[i].def != other.rules[i].def {
			return false
		}
	}
	return true
}
