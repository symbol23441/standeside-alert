package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"standeside-alert/internal/channel"
	"standeside-alert/internal/postproc"
)

// Delivery to every configured channel, retrying only the channels that failed.
//
// Each new line is offered to every channel once and then the cursor moves on.
// A channel that fails keeps the line in its own retry queue, saved in the state
// file. Later runs retry the head of that queue with exponential backoff, and only
// on that channel. While a channel's queue is not empty, new lines join the end of
// it instead of being sent, so the channel still gets lines in order and a dead
// service is not hit once per line. A line is dropped for a channel after
// ALERT_RETRY_MAX attempts. A healthy channel is never held up by a broken one.
//
// A line is fully sent once every channel has taken it: the cursor has passed it
// and it is in no retry queue.

// retryItem is one line waiting in a channel's retry queue.
type retryItem struct {
	Text     string `json:"text"`
	Attempts int    `json:"attempts"` // failed attempts so far
	Next     int64  `json:"next"`     // unix seconds of the next attempt; 0 = as soon as it is the head
}

// chans are the channels from ALERT_CHANNEL, resolved once per process.
var chans []channel.Channel

func loadChannels() error {
	if chans != nil {
		return nil
	}
	env := channel.FromEnviron()
	// Channels see the same resolved paths as the dispatcher, even when they came from defaults.
	env["ALERTS_FILE"], env["ALERT_SENT_LOG"] = cfg.alertsFile, cfg.sentLog
	list, err := channel.Get(env)
	if err != nil {
		return err
	}
	chans = list
	return nil
}

// rules is the post-processing from ALERT_RULES, loaded once per process; nil = none.
var rules *postproc.Rules

// loadTimezone resolves ALERT_TZ. An empty value leaves times as written; a name
// time.LoadLocation rejects is a startup error.
func loadTimezone() error {
	cfg.location = nil
	name := os.Getenv("ALERT_TZ")
	if name == "" {
		return nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return fmt.Errorf("ALERT_TZ: %v", err)
	}
	cfg.location = loc
	return nil
}

func loadRules() error {
	rules = nil
	if cfg.rulesFile == "" {
		return nil
	}
	r, err := postproc.Load(cfg.rulesFile, postproc.Options{Location: cfg.location})
	if err != nil {
		return fmt.Errorf("ALERT_RULES: %v", err)
	}
	rules = r
	return nil
}

// ruleMessage is what the rules make of a line that is already marked: the
// dispatcher's own failure alert goes out as written, otherwise the rules
// decide, and the result is truncated. filtered means no message at all.
// It only reads; sending and logging the fallback stay with the caller.
func ruleMessage(line string) (text string, filtered bool, res postproc.Result) {
	return previewMessage(line, rules, cfg.maxMsgBytes)
}

// previewMessage is ruleMessage for one rule set and one size limit, so a
// caller that holds neither the package rules nor cfg can still compute it.
func previewMessage(line string, rs *postproc.Rules, maxBytes int) (text string, filtered bool, res postproc.Result) {
	if rs == nil || isSelfAlert(line) {
		return clipTo(line, maxBytes), false, postproc.Result{Action: postproc.Raw, Rule: -1}
	}
	res = rs.Apply(line)
	if res.Action == postproc.Filter {
		return "", true, res
	}
	if res.Action == postproc.Render {
		return clipTo(res.Text, maxBytes), false, res
	}
	return clipTo(line, maxBytes), false, res
}

// message is the message every channel gets, or "" when the alert is filtered
// out. A fallback to the alert as written is logged here, on the way to a send;
// ruleMessage itself only decides.
func message(line string) (string, bool, []int) {
	text, filtered, res := ruleMessage(line)
	if res.Reason != "" {
		logf("rule %d: %s; sending the alert as written", res.Rule+1, res.Reason)
	}
	return text, filtered, res.To
}

// receives reports whether c gets an alert whose deciding rule sends to the
// instance ids in to. No ids means every channel; otherwise only a channel whose
// instance id is listed, with no exception.
func receives(c channel.Channel, to []int) bool {
	if len(to) == 0 {
		return true
	}
	id := channel.ID(c)
	for _, t := range to {
		if t == id {
			return true
		}
	}
	return false
}

// checkRuleTargets fails when a rule sends to an instance id ALERT_CHANNEL does
// not list: a config error, like a template that does not exist.
func checkRuleTargets() error {
	have := map[int]bool{}
	for _, c := range chans {
		have[channel.ID(c)] = true
	}
	refs := rules.ChannelRefs()
	ids := make([]int, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		if !have[id] {
			return fmt.Errorf("ALERT_RULES: rule %d sends to channel %d, which ALERT_CHANNEL does not list", refs[id][0], id)
		}
	}
	return nil
}

// isSelfAlert reports whether line is the dispatch_failing alert selfAlert writes.
func isSelfAlert(line string) bool {
	var a struct{ Src, Kind string }
	return json.Unmarshal([]byte(line), &a) == nil && a.Src == "alert-dispatch" && a.Kind == "dispatch_failing"
}

// tally is what happened during this run; run() turns it into the exit code and logs.
var tally struct {
	failed   int   // failed send attempts
	lastErr  error // the latest of them
	lastSend time.Time
}

var now = time.Now

// attempt sends text on c once, pacing sends by ALERT_MIN_INTERVAL_MS.
func attempt(c channel.Channel, text string) error {
	if cfg.minInterval > 0 && !tally.lastSend.IsZero() {
		if wait := cfg.minInterval - time.Since(tally.lastSend); wait > 0 {
			time.Sleep(wait)
		}
	}
	err := c.Send(text)
	tally.lastSend = time.Now()
	if err != nil {
		tally.failed++
		tally.lastErr = err
		logf("%s: %v", c.Name(), err)
	}
	return err
}

// backoff is the wait after the n-th failed attempt: base·2^(n-1), at most ALERT_RETRY_BACKOFF_MAX_SEC.
func backoff(n int) time.Duration {
	return backoffFor(cfg.backoffBase, cfg.backoffMax, n)
}

// backoffFor is backoff for explicit settings, so the resident computes the
// same waits from the snapshot's resolved values.
func backoffFor(base, limit time.Duration, n int) time.Duration {
	d := base
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// failed records a failed attempt on it and reports whether to keep retrying it.
func failed(name string, it *retryItem) bool {
	it.Attempts++
	if cfg.retryMax > 0 && it.Attempts >= cfg.retryMax {
		logf("%s: giving up on a line after %d attempt(s): %s", name, it.Attempts, clipRunes(it.Text, 200))
		return false
	}
	it.Next = now().Add(backoff(it.Attempts)).Unix()
	return true
}

// enqueue appends it to name's queue, dropping the oldest line beyond ALERT_RETRY_QUEUE_MAX.
func enqueue(st *state, name string, it retryItem) {
	q := append(st.Retry[name], it)
	if over := len(q) - cfg.queueMax; cfg.queueMax > 0 && over > 0 {
		logf("%s: retry queue full (%d), dropping %d oldest line(s)", name, cfg.queueMax, over)
		q = q[over:]
	}
	st.Retry[name] = q
}

// deliver offers one new line to every channel; failures go to that channel's queue.
// A filtered alert goes to none of them. A phone channel gets the alert JSON; every
// other channel gets the rules' result. The queue keeps the message as sent, so a
// retry resends exactly that.
func deliver(st *state, line string) {
	text, filtered, to := message(line)
	if filtered {
		return // not sent, not queued, not logged as failed
	}
	for _, c := range chans {
		if !receives(c, to) {
			continue // the deciding rule sends elsewhere
		}
		sent := text
		if channel.PlacesCalls(c) {
			sent = truncate(line)
		}
		name := c.Name()
		if len(st.Retry[name]) > 0 {
			enqueue(st, name, retryItem{Text: sent})
			continue
		}
		if attempt(c, sent) == nil {
			continue
		}
		if it := (retryItem{Text: sent}); failed(name, &it) {
			enqueue(st, name, it)
		}
	}
}

// retryQueues works through each channel's queue in order until a line is not due
// or fails; at most ALERT_BATCH_MAX lines per channel per run.
func retryQueues(st *state) {
	configured := map[string]bool{}
	for _, c := range chans {
		name := c.Name()
		configured[name] = true
		q := st.Retry[name]
		for n := 0; len(q) > 0 && n < cfg.batchMax && q[0].Next <= now().Unix(); n++ {
			if attempt(c, q[0].Text) == nil {
				q = q[1:]
				continue
			}
			if !failed(name, &q[0]) {
				q = q[1:]
			}
			break // still failing: leave the rest for a later run
		}
		if len(q) == 0 {
			delete(st.Retry, name)
		} else {
			st.Retry[name] = q
		}
	}
	for name, q := range st.Retry {
		if !configured[name] {
			logf("%s: no longer in ALERT_CHANNEL, dropping %d queued line(s)", name, len(q))
			delete(st.Retry, name)
		}
	}
}

// queued describes the retry queues for the log, e.g. "email=3 feishu=1"; "" if all are empty.
func queued(st *state) string {
	var parts []string
	for name, q := range st.Retry {
		parts = append(parts, fmt.Sprintf("%s=%d", name, len(q)))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}
