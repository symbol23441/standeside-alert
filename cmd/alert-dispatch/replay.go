package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"standeside-alert/internal/aggregate"
	"standeside-alert/internal/postproc"
)

// replayTime is how every timestamp in the replay output is written.
const replayTime = "2006-01-02T15:04:05.000Z"

// replayUsage is printed when --replay-for is not a duration, and the process exits 2.
const replayUsage = "usage: alert-dispatch --replay [--replay-for <duration>] [file]"

// replayMain is the --replay branch of main. args are the arguments after --replay:
// an optional --replay-for <duration> and an optional file name. With no file it
// reads standard input. It does not load channels or state.
func replayMain(args []string) int {
	var extra time.Duration
	var file string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--replay-for":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, replayUsage)
				return 2
			}
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil {
				fmt.Fprintln(os.Stderr, replayUsage)
				return 2
			}
			extra = d
		case strings.HasPrefix(a, "--replay-for="):
			d, err := time.ParseDuration(strings.TrimPrefix(a, "--replay-for="))
			if err != nil {
				fmt.Fprintln(os.Stderr, replayUsage)
				return 2
			}
			extra = d
		default:
			if file != "" {
				fmt.Fprintln(os.Stderr, replayUsage)
				return 2
			}
			file = a
		}
	}
	in := io.Reader(os.Stdin)
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "alert-dispatch: %v\n", err)
			return 1
		}
		defer f.Close()
		in = f
	}
	return replay(in, extra, os.Stdout, os.Stderr)
}

// replay reads in line by line and writes what aggregation and the rules would
// do with it, one minute per simulated round, the way a live run ends. extra is
// the --replay-for duration; 0 does not extend the simulation. It sends nothing
// and touches no state file or alerts file.
//
// The exit code is 1 on a configuration error, with nothing written to out and
// the error written to errw; otherwise 0.
func replay(in io.Reader, extra time.Duration, out, errw io.Writer) int {
	if err := loadTimezone(); err != nil {
		fmt.Fprintf(errw, "alert-dispatch: %v\n", err)
		return 1
	}
	if err := loadRules(); err != nil {
		fmt.Fprintf(errw, "alert-dispatch: %v\n", err)
		return 1
	}
	if err := loadAggregates(); err != nil {
		fmt.Fprintf(errw, "alert-dispatch: %v\n", err)
		return 1
	}
	return replayLoaded(in, extra, out, errw)
}

// replayLoaded is replay with the rules and aggregate rules already in the
// package variables rules and aggs.
func replayLoaded(in io.Reader, extra time.Duration, out, errw io.Writer) int {
	// Replay never calls loadConfig, so the size limit would otherwise be 0 and
	// every message would be clipped to nothing. Use the same default a run uses.
	if cfg.maxMsgBytes == 0 {
		cfg.maxMsgBytes = 4000
	}
	st := &aggregate.State{}
	if aggs != nil {
		aggs.Prepare(st)
	}

	var (
		clock  time.Time
		have   bool // a line with a time has been seen, so clock is real
		n      int  // lines that were not empty
		kept   int
		dropd  int
		derivd int
	)
	sc := bufio.NewScanner(in)
	// A real alert line can be long; the default token limit is 64KiB.
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		n++
		t := lineTime(line)
		if t.IsZero() {
			if have {
				t = clock // no ts of its own: it takes the previous line's time
			} else {
				t = time.Unix(0, 0) // the first line has none either: 1970-01-01T00:00:00Z
			}
		}
		if have && t.Before(clock) {
			t = clock // the clock does not go backwards
		}
		// Before the first line the clock is the zero time. There is no minute
		// to simulate before the input starts, and walking them would replay
		// every minute since year 1.
		if have {
			derivd += replayMinutes(st, clock, t, out)
		}
		clock, have = t, true
		k, d, m := replayLine(st, line, t, n, out)
		kept += k
		dropd += d
		derivd += m
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(errw, "alert-dispatch: %v\n", err)
		return 1
	}
	end := clock
	if aggs != nil {
		end = end.Add(aggs.Longest())
	}
	end = end.Add(extra)
	end = ceilMinute(end)
	derivd += replayMinutes(st, clock, end, out)
	fmt.Fprintf(out, "%d line(s), %d kept, %d dropped, %d derived\n", n, kept, dropd, derivd)
	return 0
}

// lineTime reads a line's ts. The zero time means there is none, or it does not parse.
func lineTime(line string) time.Time {
	var head struct {
		TS string `json:"ts"`
	}
	if json.Unmarshal([]byte(line), &head) != nil || head.TS == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, head.TS)
	if err != nil {
		return time.Time{}
	}
	return t
}

// ceilMinute rounds t up to the next whole UTC minute. A time already on a
// minute stays there.
func ceilMinute(t time.Time) time.Time {
	t = t.UTC()
	truncated := t.Truncate(time.Minute)
	if truncated.Equal(t) {
		return t
	}
	return truncated.Add(time.Minute)
}

// replayMinutes ticks every whole UTC minute m with from < m <= to, and prints
// what each tick produced. It returns how many derived alerts were printed.
func replayMinutes(st *aggregate.State, from, to time.Time, out io.Writer) int {
	if aggs == nil || !aggregating() {
		return 0
	}
	n := 0
	for _, m := range minutesBetween(from, to) {
		res := aggs.Tick(st, m, true)
		n += writeDerived(res, m, out)
	}
	return n
}

// minutesBetween lists the whole UTC minutes m with from < m <= to, in order.
func minutesBetween(from, to time.Time) []time.Time {
	if !to.After(from) {
		return nil
	}
	// The first whole minute strictly after from.
	start := from.UTC().Truncate(time.Minute).Add(time.Minute)
	var out []time.Time
	for m := start; !m.After(to); m = m.Add(time.Minute) {
		out = append(out, m)
	}
	return out
}

// replayLine offers one line and prints its fate. Lines that are not a JSON
// object, and the dispatcher's own dispatch_failing line, skip aggregation and
// are printed as kept. It returns how many lines were kept, dropped and derived.
func replayLine(st *aggregate.State, line string, t time.Time, n int, out io.Writer) (kept, dropped, derived int) {
	when := t.UTC().Format(replayTime)
	if !aggregating() || isSelfAlert(line) || mark(line) != line {
		writeKept(out, when, n, line)
		return 1, 0, 0
	}
	res := aggs.Offer(st, line, t)
	if res.Drop {
		fmt.Fprintf(out, "[%s] line %d: dropped by %s\n", when, n, strings.Join(res.DroppedBy, ", "))
		dropped = 1
	} else {
		writeKept(out, when, n, line)
		kept = 1
	}
	derived = writeDerived(res, t, out)
	return kept, dropped, derived
}

// writeKept prints one kept line and the message the rules make of it.
func writeKept(out io.Writer, when string, n int, line string) {
	text, filtered, res := previewMessage(mark(line), rules, cfg.maxMsgBytes)
	fmt.Fprintf(out, "[%s] line %d: kept%s\n", when, n, filterSuffix(filtered, res))
	if !filtered {
		writeMessage(out, text)
	}
}

// writeDerived prints each derived alert, tagged with the rule that produced it
// and the simulated run it came out of. It returns how many it printed.
func writeDerived(res aggregate.Out, run time.Time, out io.Writer) int {
	for i, line := range res.Derived {
		name := ""
		if i < len(res.DerivedBy) {
			name = res.DerivedBy[i]
		}
		when := derivedStamp(line)
		text, filtered, pres := previewMessage(line, rules, cfg.maxMsgBytes)
		fmt.Fprintf(out, "[%s] derived by %s (at run %s)%s\n",
			when, name, run.UTC().Format(replayTime), filterSuffix(filtered, pres))
		if !filtered {
			writeMessage(out, text)
		}
	}
	return len(res.Derived)
}

// derivedStamp is a derived alert's own ts, written the way every other time is.
// The engine just built the line, so it parses; a failure shows the zero time.
func derivedStamp(line string) string {
	t := lineTime(line)
	return t.UTC().Format(replayTime)
}

// filterSuffix is the trailing ", filtered by rule N" of a line the rules filter.
func filterSuffix(filtered bool, res postproc.Result) string {
	if !filtered {
		return ""
	}
	return fmt.Sprintf(", filtered by rule %d", res.Rule+1)
}

// writeMessage prints a message indented two spaces on every line.
func writeMessage(out io.Writer, text string) {
	if text == "" {
		fmt.Fprintln(out, "  ")
		return
	}
	for _, line := range strings.Split(text, "\n") {
		fmt.Fprintf(out, "  %s\n", line)
	}
}
