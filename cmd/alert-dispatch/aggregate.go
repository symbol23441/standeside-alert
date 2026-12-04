package main

import (
	"fmt"
	"os"

	"standeside-alert/internal/aggregate"
)

// aggs is what ALERT_AGGREGATES loaded; nil means there is no aggregation.
var aggs *aggregate.Rules

// loadAggregates reads cfg.aggFile. Unset, it leaves aggs nil and returns nil.
// A file that is missing or does not check is a config error, reported before
// the cursor is read so the state file is not touched.
func loadAggregates() error {
	aggs = nil
	if cfg.aggFile == "" {
		return nil
	}
	host, _ := os.Hostname()
	rs, err := aggregate.Load(cfg.aggFile, aggregate.Options{Host: host})
	if err != nil {
		return fmt.Errorf("ALERT_AGGREGATES: %v", err)
	}
	aggs = rs
	return nil
}

// aggregating reports whether this run has aggregate rules to apply.
func aggregating() bool {
	return aggs != nil && aggs.Len() > 0
}

// offerLine runs one alert through the aggregate rules. A panic is logged and
// the aggregate state is reset, and the line is then treated as if there were
// no aggregation: the caller delivers it as written.
func offerLine(st *state, line string) (out aggregate.Out, failed bool) {
	defer func() {
		if r := recover(); r != nil {
			logf("aggregate: %v", r)
			st.Aggregate = &aggregate.State{}
			failed = true
		}
	}()
	out = aggs.Offer(st.Aggregate, line, now())
	return out, false
}

// tickAggregates is the check at the end of a round. A panic is logged and the
// aggregate state is reset; there is no original alert to fall back to.
func tickAggregates(st *state, caughtUp bool) (out aggregate.Out, failed bool) {
	defer func() {
		if r := recover(); r != nil {
			logf("aggregate: %v", r)
			st.Aggregate = &aggregate.State{}
			failed = true
		}
	}()
	out = aggs.Tick(st.Aggregate, now(), caughtUp)
	return out, false
}

// logNotes writes the notes one Offer or Tick produced.
func logNotes(notes []string) {
	for _, note := range notes {
		logf("aggregate: %s", note)
	}
}

// deliverDerived sends each derived alert through the rules and channels.
func deliverDerived(st *state, derived []string) {
	for _, line := range derived {
		deliver(st, line)
	}
}
