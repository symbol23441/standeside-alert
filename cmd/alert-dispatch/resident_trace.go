package main

// Traces follow one alert through the resident: read, aggregation, rules, and
// each channel's delivery or retry result. The unified entry uses them for the
// page's 发送测试告警 tracking (spec: 写入带唯一标识的测试告警，跟踪读取、聚合、
// 规则、各渠道投递或重试结果；被拦截、过滤或等待聚合时给出原因).
//
// A trace is registered with Track(marker) and follows every line that
// contains the marker as a substring — the test alert the page writes carries
// a unique marker. Events are appended as the rounds touch the line; Done
// closes once every receiver of the line has an outcome (sent, filtered,
// given up, dropped, or waiting to retry), so the caller knows when to stop
// polling. Traces are in-memory only: after a restart the backlogs still
// deliver, but nothing follows them. A trace is removed when Close is called,
// or by the round's sweep after a minute past done, or when the live set
// exceeds a small bound.

import (
	"strings"
	"sync"
	"time"
)

// TraceEvent is one thing that happened to a traced alert. Stages: "read"
// (line taken from the alerts file), "aggregate" (absorbed, kept, or a derived
// alert), "rule" (the deciding dispatch rule), "channel" (one instance's
// outcome) and "queue" (housekeeping outcomes such as a drop for a full queue).
type TraceEvent struct {
	At     time.Time `json:"at"`
	Stage  string    `json:"stage"`
	Detail string    `json:"detail"`
}

// Trace is one followed alert. All methods are safe for concurrent use.
type Trace struct {
	marker string
	res    *Resident

	mu      sync.Mutex
	events  []TraceEvent
	outstd  int // receivers with no outcome yet; Done closes at zero
	done    chan struct{}
	isDone  bool
	created time.Time
	usedAt  time.Time
}

// Track starts following every line that contains marker. An empty marker, or
// a marker already being followed, yields nil: the page generates a fresh one
// per test alert.
func (r *Resident) Track(marker string) *Trace {
	if marker == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.traces[marker]; ok {
		return nil
	}
	// Keep the live set small: evict finished traces first, then the oldest,
	// so a caller that forgets to Close cannot grow it without bound.
	if len(r.traces) >= traceMaxLive {
		if victim := r.oldestTraceLocked(true); victim != "" {
			r.closeTraceLocked(victim)
		} else if victim := r.oldestTraceLocked(false); victim != "" {
			r.closeTraceLocked(victim)
		}
	}
	now := r.nowFn()
	t := &Trace{marker: marker, res: r, done: make(chan struct{}), created: now, usedAt: now}
	r.traces[marker] = t
	r.traceOrder = append(r.traceOrder, marker)
	return t
}

// Events is the trace so far, oldest first. The slice is a copy: the caller
// may keep and serialize it.
func (t *Trace) Events() []TraceEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]TraceEvent, len(t.events))
	copy(out, t.events)
	return out
}

// Done closes when every receiver of the traced alert has an outcome. A trace
// that matched no delivery — filtered before any channel, or no enabled
// channel at all — is done as soon as its round recorded that.
func (t *Trace) Done() <-chan struct{} { return t.done }

// Marker is the substring the trace follows.
func (t *Trace) Marker() string { return t.marker }

// Lookup returns the live trace following marker, or nil when none is: not
// started, already closed, swept a minute after finishing, or the sender has
// restarted (traces are in-memory only). The web trace endpoint answers 404
// on it.
func (r *Resident) Lookup(marker string) *Trace {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.traces[marker]
}

// Close removes the trace. Events stays readable afterwards.
func (t *Trace) Close() {
	t.res.mu.Lock()
	defer t.res.mu.Unlock()
	t.res.closeTraceLocked(t.marker)
}

const (
	traceMaxLive = 64
	traceTTL     = time.Minute // how long a finished trace stays listed
)

// oldestTraceLocked is the marker of the oldest trace that is (done) or is
// not, "" when there is none.
func (r *Resident) oldestTraceLocked(done bool) string {
	for _, m := range r.traceOrder {
		t := r.traces[m]
		t.mu.Lock()
		isDone := t.isDone
		t.mu.Unlock()
		if isDone == done {
			return m
		}
	}
	return ""
}

// closeTraceLocked removes marker from the live set and marks its trace done.
func (r *Resident) closeTraceLocked(marker string) {
	t, ok := r.traces[marker]
	if !ok {
		return
	}
	delete(r.traces, marker)
	for i, m := range r.traceOrder {
		if m == marker {
			r.traceOrder = append(r.traceOrder[:i], r.traceOrder[i+1:]...)
			break
		}
	}
	t.mu.Lock()
	if !t.isDone {
		t.isDone = true
		close(t.done)
	}
	t.mu.Unlock()
}

// sweepTracesLocked removes traces that finished more than traceTTL ago. It
// runs once per round.
func (r *Resident) sweepTracesLocked() {
	now := r.nowFn()
	for _, m := range append([]string(nil), r.traceOrder...) {
		t := r.traces[m]
		t.mu.Lock()
		stale := t.isDone && now.Sub(t.usedAt) > traceTTL
		t.mu.Unlock()
		if stale {
			r.closeTraceLocked(m)
		}
	}
}

// matchTracesLocked lists the traces following line, refreshing their use time.
func (r *Resident) matchTracesLocked(line string) []*Trace {
	var out []*Trace
	for _, m := range r.traceOrder {
		t := r.traces[m]
		if strings.Contains(line, m) {
			t.mu.Lock()
			t.usedAt = r.nowFn()
			t.mu.Unlock()
			out = append(out, t)
		}
	}
	return out
}

// traceAdd appends one event to every given trace, with no effect on Done.
func traceAdd(traces []*Trace, stage, detail string) {
	at := time.Now()
	for _, t := range traces {
		t.mu.Lock()
		t.events = append(t.events, TraceEvent{At: at, Stage: stage, Detail: detail})
		t.mu.Unlock()
	}
}

// traceWait records one more receiver waiting for an outcome (the page's
// channel card shows it as queued).
func traceWait(traces []*Trace, detail string) {
	for _, t := range traces {
		t.mu.Lock()
		t.events = append(t.events, TraceEvent{At: time.Now(), Stage: "channel", Detail: detail})
		t.outstd++
		t.mu.Unlock()
	}
}

// traceOutcome records one receiver's outcome; at zero outstanding the trace
// is done and Done closes.
func traceOutcome(traces []*Trace, stage, detail string) {
	for _, t := range traces {
		t.mu.Lock()
		t.usedAt = time.Now()
		t.events = append(t.events, TraceEvent{At: time.Now(), Stage: stage, Detail: detail})
		if t.outstd > 0 {
			t.outstd--
		}
		if t.outstd == 0 && !t.isDone {
			t.isDone = true
			close(t.done)
		}
		t.mu.Unlock()
	}
}
