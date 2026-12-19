package main

// The resident sender: the long-running half of the dispatcher (spec 发送与故障
// 恢复). One process holds the alerts-file cursor, every channel's retry queue
// and the aggregate state, and every few seconds it
//
//   - reloads the configuration if the directory changed (整套校验后才替换),
//   - reads the new lines of the alerts file, runs them through the aggregate
//     rules and then the dispatch rules, and queues one message per enabled
//     channel (无渠道时游标继续前移，停用的渠道不接收新增告警),
//   - ticks the aggregates whether or not there were new lines (无新行也处理
//     超时), advancing the aggregate clock only when the file was read to its
//     end (追平文件后才推进聚合时钟),
//   - rotates the alerts and sent logs when due, draining any tail first,
//   - saves cursor, queues and aggregate state in one versioned file.
//
// Delivery is per channel: one worker goroutine per enabled channel pulls from
// that channel's queue head and sends. Channels fail and recover separately,
// a slow channel delays only its own queue, and a channel keeps its order
// (同一渠道保持顺序): new messages join the tail while earlier ones are sent or
// retried with the same capped backoff the one-shot run uses. The queue holds
// the text exactly as it is to be sent, so a retry resends that text whatever
// the rules say now.
//
// At-least-once comes from one rule: a message is only ever sent while it sits
// in a queue that a completed round has persisted. A crash therefore either
// leaves the message queued (delivered again after restart) or leaves the
// cursor before its line (read again) — a repeat, never a loss. Confirming a
// send pops the queue and persists; a crash between send and confirm repeats
// it, which is the documented trade-off.
//
// Queues are keyed by channel fingerprint (id + type + parameters), so a
// backlog can only resume for the same target it was queued for; a changed
// target's backlog becomes an orphan that DropOrphans removes after the
// caller's confirmation. A disabled channel keeps its queue untouched and
// stops sending; re-enabling it resumes.
//
// The unified entry wires this up as:
//
//	res, err := NewResident(store, alertsFile) // single-instance lock, state load
//	err = res.Run(ctx)                         // returns on ctx
//	res.Status()                               // serializable health state
//	res.Track(marker)                          // 发送测试告警 tracking
//	NewRuntimeHandler(store, res)              // web: status, test alerts, and
//	                                           // the import/restore queue seam
//	                                           // (CountBacklog, ClearChangedBacklog)

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"standeside-alert/internal/aggregate"
	"standeside-alert/internal/channel"
	conf "standeside-alert/internal/config"
	"standeside-alert/internal/postproc"
)

// defaultScanEvery is the scan interval: 默认每 3 秒检查新增行、到期聚合及重试.
const defaultScanEvery = 3 * time.Second

// chanInst is one configured channel instance as the resident runs it: its
// configuration, its fingerprint, and the built channel when it is enabled and
// builds. err carries a build failure (a bad webhook URL, say): the channel
// takes no part this round and the status shows why.
type chanInst struct {
	cfg conf.Channel
	fp  string
	ch  channel.Channel // nil when disabled or failed to build
	err string
}

// chanWorker sends for one enabled channel. It owns nothing but its pacing
// clock; the queue is shared with the resident under the resident's mutex.
type chanWorker struct {
	inst *chanInst
	q    *chanQueue
	stop chan struct{}
	wake chan struct{}
	// lastSend paces this channel's sends by min_interval_ms; only the worker
	// goroutine touches it.
	lastSend time.Time
}

// nudge wakes the worker if it is waiting; a busy worker picks the new work up
// on its own.
func (w *chanWorker) nudge() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Resident is one running (or ready) resident sender. All of its state is
// guarded by mu; workers hold it only to take and settle queue items, and the
// rounds hold it throughout, so the file the rounds write is always a whole
// snapshot of cursor, queues and aggregate state.
type Resident struct {
	store      *conf.Store
	alertsFile string
	sentLog    string
	stateFile  string
	lockFile   *os.File
	version    string
	scanEvery  time.Duration
	nowFn      func() time.Time // the clock the rounds and backoffs use

	mu sync.Mutex

	snap     *conf.Snapshot // the set in use
	sett     conf.Resolved
	loc      *time.Location
	rules    *postproc.Rules
	aggs     *aggregate.Rules
	aggState *aggregate.State

	cursor      cursor
	consec      int // consecutive failing rounds
	roundFails  int // send failures since the last round started
	lastFailErr error
	seq         uint64

	queues       map[string]*chanQueue  // by fingerprint, kept for orphans too
	insts        map[string]*chanInst   // configured channels, by fingerprint
	order        []*chanInst            // the same, in configuration file order
	workers      map[string]*chanWorker // running workers, by fingerprint
	workersDirty bool

	dirty          bool
	digest         string
	configErr      string
	configLoadedAt time.Time
	lastScan       time.Time
	lastPersist    time.Time
	lastPersistErr string
	startedAt      time.Time

	traces     map[string]*Trace
	traceOrder []string

	wakeMain  chan struct{}
	running   bool
	closeOnce sync.Once
}

// NewResident builds the resident sender for the configuration directory
// store: it takes the single-instance lock next to the state file, loads the
// versioned state, and validates the configuration the store holds. alertsFile
// is the file to read alerts from; empty means the configured one
// (settings.json alerts_file, then ALERTS_FILE, then the default). Any problem
// — a lock another sender holds, an unreadable state file, an invalid
// timezone — is an error and nothing is touched.
func NewResident(store *conf.Store, alertsFile string) (*Resident, error) {
	if store == nil {
		return nil, fmt.Errorf("NewResident: no configuration store")
	}
	sett := store.Current().Settings.Resolved(os.Getenv)
	if alertsFile == "" {
		alertsFile = sett.AlertsFile
	}
	r := &Resident{
		store:      store,
		alertsFile: alertsFile,
		version:    version,
		scanEvery:  defaultScanEvery,
		nowFn:      time.Now,
		wakeMain:   make(chan struct{}, 1),
		queues:     map[string]*chanQueue{},
		insts:      map[string]*chanInst{},
		workers:    map[string]*chanWorker{},
		traces:     map[string]*Trace{},
		startedAt:  time.Now(),
	}
	r.stateFile = residentStatePath(alertsFile, sett)

	// The single-instance lock: one exclusive flock held for as long as the
	// resident lives, so two senders can never consume the same file.
	lockPath := r.stateFile + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open the single-instance lock %s: %v", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another alert sender already holds %s: %v", lockPath, err)
	}
	r.lockFile = f

	st, err := loadResidentState(r.stateFile)
	if err != nil {
		r.releaseLock()
		return nil, err
	}
	r.cursor = st.cursor
	r.consec = st.ConsecutiveFailures
	if st.Aggregate != nil {
		r.aggState = st.Aggregate
	} else {
		r.aggState = &aggregate.State{}
	}
	for fp, vq := range st.Retry {
		q := &chanQueue{idNum: vq.ID, fp: fp, items: vq.Queue}
		if c, ok := store.Current().Channel(vq.ID); ok {
			q.id = c.Name
		} else {
			q.id = fmt.Sprintf("channel %d", vq.ID)
		}
		r.queues[fp] = q
	}

	r.mu.Lock()
	err = r.applySnapshotLocked()
	r.mu.Unlock()
	if err != nil {
		r.releaseLock()
		return nil, err
	}
	return r, nil
}

// residentStatePath is where the resident keeps its state: the configured
// state_file, or the default next to the alerts file the resident was given
// (which an alerts_file override moves with it).
func residentStatePath(alertsFile string, sett conf.Resolved) string {
	const stateFileName = ".alert-dispatch.state"
	def := filepath.Join(filepath.Dir(sett.AlertsFile), stateFileName)
	if sett.StateFile != def {
		return sett.StateFile // set in settings.json or the environment
	}
	return filepath.Join(filepath.Dir(alertsFile), stateFileName)
}

// resolvedSentLog is the sent log for the alerts file the resident reads: the
// configured sent_log, or the default next to that file.
func resolvedSentLog(alertsFile string, sett conf.Resolved) string {
	const sentLogName = "alerts-sent.log"
	def := filepath.Join(filepath.Dir(sett.AlertsFile), sentLogName)
	if sett.SentLog != def {
		return sett.SentLog
	}
	return filepath.Join(filepath.Dir(alertsFile), sentLogName)
}

// releaseLock lets go of the single-instance lock.
func (r *Resident) releaseLock() {
	if r.lockFile != nil {
		syscall.Flock(int(r.lockFile.Fd()), syscall.LOCK_UN)
		r.lockFile.Close()
		r.lockFile = nil
	}
}

// Close stops any running rounds' workers and releases the single-instance
// lock. Run calls it on the way out; a caller that never runs the resident
// calls it to let the lock go.
func (r *Resident) Close() {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		for fp, w := range r.workers {
			close(w.stop)
			delete(r.workers, fp)
		}
		r.mu.Unlock()
		r.releaseLock()
	})
}

// Run drives the resident until ctx is done: one round immediately, then one
// per scan interval, or sooner when a worker has state worth persisting. It
// returns ctx.Err() on shutdown and releases the single-instance lock.
func (r *Resident) Run(ctx context.Context) error {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return fmt.Errorf("resident is already running")
	}
	r.running = true
	r.startedAt = r.nowFn()
	if r.scanEvery <= 0 {
		r.scanEvery = defaultScanEvery
	}
	r.mu.Unlock()
	defer r.Close()

	ensureAlertsFile(r.alertsFile)
	r.round(ctx)
	ticker := time.NewTicker(r.scanEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.round(ctx)
		case <-r.wakeMain:
			r.round(ctx)
		}
	}
}

// wakeMainNudge asks for a round before the next tick: a worker has settled a
// send, so the queues changed and the state file should catch up soon.
func (r *Resident) wakeMainNudgeLocked() {
	select {
	case r.wakeMain <- struct{}{}:
	default:
	}
}

// round is one scan. Everything between the read and the save happens under
// the mutex, so workers see the file's state only after the round has saved
// it — which is what keeps delivery at-least-once.
func (r *Resident) round(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastScan = r.nowFn()

	// 1. The configuration: reload when the directory changed. A set that does
	// not validate is an error and the previous set keeps working. Reload only
	// reports disk changes; the store also moves when the web in this process
	// saves (the page's own writes), which the digest the set in use was
	// loaded at notices.
	changed, err := r.store.Reload()
	switch {
	case err != nil:
		if err.Error() != r.configErr {
			logf("config: %v; still running the set loaded at %s", err, r.configLoadedAt.Format(time.RFC3339))
		}
		r.configErr = err.Error()
	case changed || r.snap == nil || r.digest != r.store.Digest():
		if err := r.applySnapshotLocked(); err != nil {
			r.configErr = err.Error()
			logf("config: %v; still running the set loaded at %s", err, r.configLoadedAt.Format(time.RFC3339))
		}
	case r.configErr != "":
		// The files on disk match the set in use again: the last failed
		// attempt's error is stale, and the round clears it.
		r.configErr = ""
		logf("config: the set on disk is valid again")
	}
	r.syncWorkersLocked(ctx)

	// 2. New lines, up to batch_max this round; the rest wait their turn.
	size := fileSize(r.alertsFile)
	lines := readPending(r.alertsFile, &r.cursor)
	processed := 0
	for _, l := range lines {
		if processed >= max(r.sett.BatchMax, 0) {
			break
		}
		r.processLineLocked(l)
		processed++
	}
	caughtUp := processed == len(lines) && r.cursor.Offset >= size

	// 3. Aggregates tick whether or not there were new lines.
	if r.aggregatingLocked() {
		wmBefore := r.aggState.Watermark
		out, failed := r.tickAggregatesLocked(caughtUp)
		if !failed {
			logNotes(out.Notes)
			r.enqueueDerivedLocked(out.Derived, nil)
			if r.aggState.Watermark != wmBefore || len(out.Derived) > 0 || len(out.Notes) > 0 {
				r.dirty = true
			}
		}
	}

	// 4. Rotation and archive pruning. A source rotation may drain a tail into
	// the queues and reset the cursor; the save below covers both together.
	r.housekeepingLocked()

	// 5. Failure bookkeeping, including the dispatcher's own alert.
	if r.roundFails > 0 {
		r.consec++
		r.dirty = true
		if r.sett.FailAlertAfter > 0 && r.consec == r.sett.FailAlertAfter {
			text := "send failed"
			if r.lastFailErr != nil {
				text = r.lastFailErr.Error()
			}
			selfAlert(r.alertsFile, r.channelSummaryLocked(), r.consec, text)
		}
		r.roundFails = 0
		r.lastFailErr = nil
	} else if r.pendingLocked() == 0 {
		if r.consec != 0 {
			r.dirty = true
		}
		r.consec = 0
	}

	// 6. Persist what changed.
	r.persistLocked()

	// 7. Hand out work: the workers only ever see what the save above kept.
	for fp, w := range r.workers {
		if q := r.queues[fp]; q != nil && len(q.items) > 0 {
			w.nudge()
		}
	}
	r.sweepTracesLocked()
}

// processLineLocked runs one alert line through aggregation, rules and the
// queues, and moves the cursor past it.
func (r *Resident) processLineLocked(l line) {
	text := l.text
	traces := r.matchTracesLocked(text)
	traceAdd(traces, "read", clipRunes(text, 200))

	var out aggregate.Out
	if r.aggregatingLocked() && !isSelfAlert(text) && mark(text) == text {
		var failed bool
		out, failed = r.offerAggregatesLocked(text)
		if failed {
			out = aggregate.Out{} // a broken engine behaves as if there were none
		}
	} else if len(traces) > 0 {
		traceAdd(traces, "aggregate", "not offered to the aggregate rules")
	}
	switch {
	case out.Drop:
		traceAdd(traces, "aggregate", fmt.Sprintf("absorbed by %s; %d derived alert(s) follow",
			strings.Join(out.DroppedBy, ", "), len(out.Derived)))
	case r.aggregatingLocked() && !isSelfAlert(text) && mark(text) == text:
		traceAdd(traces, "aggregate", "kept")
		fallthrough
	default:
		r.enqueueMessageLocked(text, traces)
	}
	r.enqueueDerivedLocked(out.Derived, traces)
	r.cursor.Inode, r.cursor.Offset = l.inode, l.end
	r.dirty = true
}

// offerAggregatesLocked offers one line to the aggregate rules. A panic is
// logged and the aggregate state is reset, and the line is then treated as if
// there were no aggregation.
func (r *Resident) offerAggregatesLocked(text string) (out aggregate.Out, failed bool) {
	defer func() {
		if p := recover(); p != nil {
			logf("aggregate: %v", p)
			r.aggState = &aggregate.State{}
			r.dirty = true
			failed = true
		}
	}()
	out = r.aggs.Offer(r.aggState, text, r.nowFn())
	return out, false
}

// tickAggregatesLocked is the round's aggregate check. A panic is logged and
// the aggregate state is reset; there is no original alert to fall back to.
func (r *Resident) tickAggregatesLocked(caughtUp bool) (out aggregate.Out, failed bool) {
	defer func() {
		if p := recover(); p != nil {
			logf("aggregate: %v", p)
			r.aggState = &aggregate.State{}
			r.dirty = true
			failed = true
		}
	}()
	out = r.aggs.Tick(r.aggState, r.nowFn(), caughtUp)
	return out, false
}

func (r *Resident) aggregatingLocked() bool {
	return r.aggs.Len() > 0
}

// enqueueDerivedLocked queues every derived alert the aggregate rules produced.
// traces carries the original line's traces, so the page follows a test alert
// into its derived alerts.
func (r *Resident) enqueueDerivedLocked(derived []string, traces []*Trace) {
	for _, text := range derived {
		traceAdd(traces, "aggregate", "derived alert")
		r.enqueueMessageLocked(text, traces)
	}
}

// enqueueMessageLocked runs one alert (original or derived) through the
// dispatch rules and queues the message on every enabled channel the deciding
// rule targets. The cursor has moved or is moving regardless: a line no
// channel takes is not offered again, and a disabled channel takes nothing new
// while paused.
func (r *Resident) enqueueMessageLocked(text string, traces []*Trace) {
	marked := mark(text)
	msg, filtered, res := previewMessage(marked, r.rules, r.sett.MaxMsgBytes)
	if res.Reason != "" {
		logf("rule %d: %s; sending the alert as written", res.Rule+1, res.Reason)
	}
	if filtered {
		traceAdd(traces, "rule", fmt.Sprintf("filtered by rule %d; no channel gets it", res.Rule+1))
		traceOutcome(traces, "rule", "filtered")
		return
	}
	switch {
	case res.Rule >= 0:
		action := "raw"
		if res.Action == postproc.Render {
			action = "render"
		}
		traceAdd(traces, "rule", fmt.Sprintf("rule %d %s → channels %s", res.Rule+1, action, channelList(res.To)))
	default:
		traceAdd(traces, "rule", "no rule matched; every enabled channel gets the alert as written")
	}

	receivers := 0
	for _, inst := range r.enabledInstsLocked() {
		if !receives(inst.ch, res.To) {
			continue
		}
		sent := msg
		if channel.PlacesCalls(inst.ch) {
			sent = clipTo(marked, r.sett.MaxMsgBytes) // a call speaks the alert's fields
		}
		r.enqueueLocked(r.queues[inst.fp], rItem{Text: sent, Traces: traces})
		traceWait(traces, fmt.Sprintf("channel %d (%s): queued", inst.cfg.ID, inst.cfg.Name))
		receivers++
	}
	if receivers == 0 {
		traceOutcome(traces, "channel", "no enabled channel receives this alert")
	}
}

// channelList renders a rule's target ids for the trace, "(all)" when the rule
// names none and every channel gets it.
func channelList(to []int) string {
	if len(to) == 0 {
		return "(all)"
	}
	parts := make([]string, len(to))
	for i, id := range to {
		parts[i] = fmt.Sprint(id)
	}
	return strings.Join(parts, ",")
}

// enqueueLocked appends it to q, keeping at most retry_queue_max items by
// dropping the oldest — never the one a worker is sending right now, whose
// outcome is still pending. The newest item always survives, so a full queue
// keeps the freshest messages in order.
func (r *Resident) enqueueLocked(q *chanQueue, it rItem) {
	r.seq++
	it.Seq = r.seq
	q.items = append(q.items, it)
	limit := max(r.sett.RetryQueueMax, 0)
	if limit <= 0 || len(q.items) <= limit {
		return
	}
	over := len(q.items) - limit
	var kept []rItem
	dropped := 0
	for _, old := range q.items {
		if dropped < over && old.Seq != q.inflight {
			dropped++
			traceOutcome(old.Traces, "queue", "dropped: the retry queue is full")
			continue
		}
		kept = append(kept, old)
	}
	q.items = kept
	logf("%s: retry queue full (%d), dropping %d oldest line(s)", q.id, limit, dropped)
}

// enabledInstsLocked lists the instances that take part in delivery, in
// configuration file order: enabled, built, without a build error.
func (r *Resident) enabledInstsLocked() []*chanInst {
	var out []*chanInst
	for _, inst := range r.order {
		if inst.ch != nil {
			out = append(out, inst)
		}
	}
	return out
}

// pendingLocked counts the messages waiting in the queues of configured
// channels (paused ones included). Orphans do not count: nothing will ever
// deliver them, and they must not hold the failure counter down.
func (r *Resident) pendingLocked() int {
	n := 0
	for fp, q := range r.queues {
		if _, ok := r.insts[fp]; ok {
			n += len(q.items)
		}
	}
	return n
}

// channelSummaryLocked is what the self-alert names as the failing channels.
func (r *Resident) channelSummaryLocked() string {
	var names []string
	for _, inst := range r.order {
		if inst.ch != nil {
			names = append(names, inst.cfg.Name)
		}
	}
	if len(names) == 0 {
		return "(none)"
	}
	return strings.Join(names, ",")
}

// applySnapshotLocked takes the store's current set as the one in use: run
// parameters, timezone, dispatch rules, aggregate rules, channel instances.
// Everything is validated before anything is replaced, so a failure leaves the
// previous set working. It runs under mu.
func (r *Resident) applySnapshotLocked() error {
	snap := r.store.Current()
	sett := snap.Settings.Resolved(os.Getenv)
	loc, err := loadLocation(sett.TZ)
	if err != nil {
		return err
	}
	rules, err := postproc.Build(snap.Rules, snap.Templates, postproc.Options{Location: loc})
	if err != nil {
		return fmt.Errorf("rules.json: %v", err)
	}
	aggs, err := snap.AggregateRules(loc)
	if err != nil {
		return fmt.Errorf("aggregates.json: %v", err)
	}

	r.sett, r.loc, r.rules = sett, loc, rules
	r.sentLog = resolvedSentLog(r.alertsFile, sett)
	r.digest = r.store.Digest()
	r.configErr = ""
	r.configLoadedAt = r.nowFn()

	// The aggregate rules swap in with a partial reset: rules that are gone,
	// disabled or changed lose their state, the others keep counting.
	if !r.aggs.Equal(aggs) {
		r.aggs = aggs
		if r.aggState == nil {
			r.aggState = &aggregate.State{}
		}
		for _, note := range r.aggs.Prepare(r.aggState) {
			logf("aggregate: %s", note)
		}
		r.dirty = true
	}

	// Channel instances: every configured one keeps its queue by fingerprint;
	// only enabled ones get a built channel and, further down, a worker.
	base := channel.FromEnviron()
	base["ALERTS_FILE"] = r.alertsFile
	base["ALERT_SENT_LOG"] = r.sentLog
	insts := map[string]*chanInst{}
	var order []*chanInst
	for _, c := range snap.Channels {
		inst := &chanInst{cfg: c, fp: channelFingerprint(c)}
		insts[inst.fp] = inst
		order = append(order, inst)
		q, ok := r.queues[inst.fp]
		if !ok {
			q = &chanQueue{idNum: c.ID, id: c.Name, fp: inst.fp}
			r.queues[inst.fp] = q
		}
		q.idNum, q.id = c.ID, c.Name
		if !c.IsEnabled() {
			continue // paused: the queue waits, nothing new is taken
		}
		env := conf.InstanceEnv(c, base)
		// A file channel reads its sent log through its declared variable;
		// an instance without its own gets the deployment's.
		if _, ok := c.Config["ALERT_SENT_LOG"]; !ok {
			env[channel.InstanceVar("ALERT_SENT_LOG", c.ID)] = r.sentLog
		}
		list, err := channel.Get(env)
		if err != nil {
			inst.err = err.Error()
			continue
		}
		inst.ch = list[0]
	}
	r.insts, r.order = insts, order
	r.workersDirty = true
	r.snap = snap
	return nil
}

// syncWorkersLocked starts and stops worker goroutines so that exactly the
// enabled, built channels have one. A configuration change restarts them all:
// the queues survive, and a worker that was mid-send settles its result into
// the same queue object before it notices the stop.
func (r *Resident) syncWorkersLocked(ctx context.Context) {
	if !r.workersDirty {
		return
	}
	r.workersDirty = false
	for fp, w := range r.workers {
		close(w.stop)
		delete(r.workers, fp)
	}
	for fp, inst := range r.insts {
		if inst.ch == nil {
			continue
		}
		w := &chanWorker{inst: inst, q: r.queues[fp], stop: make(chan struct{}), wake: make(chan struct{}, 1)}
		r.workers[fp] = w
		go r.workerLoop(ctx, w)
	}
}

// workerLoop sends one message at a time from the queue's head, so a channel
// keeps its order: nothing new goes out while an earlier message is being sent
// or waits for its backoff. A slow channel holds up only this loop.
func (r *Resident) workerLoop(ctx context.Context, w *chanWorker) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stop:
			return
		default:
		}

		r.mu.Lock()
		it := w.q.head()
		var waitFor <-chan time.Time
		send := false
		var text string
		switch {
		case it == nil || w.q.inflight != 0:
			// nothing queued, or another worker (a reload's replacement) still
			// holds the head: wait to be woken
		case it.Next > 0 && it.Next > r.nowFn().Unix():
			d := time.Duration(it.Next-r.nowFn().Unix()) * time.Second
			if timer == nil {
				timer = time.NewTimer(d)
			} else {
				timer.Reset(d)
			}
			waitFor = timer.C
		default:
			w.q.inflight = it.Seq
			text = it.Text
			send = true
		}
		if !send {
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-w.stop:
				return
			case <-w.wake:
			case <-waitFor: // nil until a backoff is due
			}
			continue
		}
		seq := it.Seq
		r.mu.Unlock()

		err := r.sendOne(w, text)

		r.mu.Lock()
		w.q.inflight = 0
		if head := w.q.head(); head != nil && head.Seq == seq {
			if err == nil {
				w.q.items = w.q.items[1:]
				w.q.sent++
				w.q.lastOKAt = time.Now()
				traceOutcome(head.Traces, "channel", "sent")
			} else {
				w.q.failed++
				r.roundFails++
				r.lastFailErr = err
				head.Attempts++
				if r.sett.RetryMax > 0 && head.Attempts >= r.sett.RetryMax {
					w.q.items = w.q.items[1:]
					logf("%s: giving up on a line after %d attempt(s): %s; last error: %v",
						w.inst.cfg.Name, head.Attempts, clipRunes(head.Text, 200), err)
					traceOutcome(head.Traces, "channel", fmt.Sprintf("given up after %d attempt(s): %v", head.Attempts, err))
				} else {
					head.Next = r.nowFn().Add(backoffFor(
						time.Duration(r.sett.RetryBackoffSec)*time.Second,
						time.Duration(r.sett.RetryBackoffMaxSec)*time.Second,
						head.Attempts,
					)).Unix()
					traceOutcome(head.Traces, "channel", fmt.Sprintf("attempt %d failed, will retry: %v", head.Attempts, err))
				}
			}
			r.dirty = true
			r.wakeMainNudgeLocked()
			// The queue may have changed hands during the send; whoever owns
			// it now should look.
			if nw := r.workers[w.inst.fp]; nw != nil && nw != w {
				nw.nudge()
			}
		}
		// else: the item was dropped from the queue meanwhile (a full queue);
		// its trace already recorded that, and there is nothing to settle.
		r.mu.Unlock()
	}
}

// sendOne paces and sends one message on the worker's channel. It runs without
// the resident mutex: a slow channel delays only its own queue.
func (r *Resident) sendOne(w *chanWorker, text string) error {
	sett := func() conf.Resolved { r.mu.Lock(); defer r.mu.Unlock(); return r.sett }()
	if ms := sett.MinIntervalMs; ms > 0 && !w.lastSend.IsZero() {
		if wait := time.Duration(ms)*time.Millisecond - time.Since(w.lastSend); wait > 0 {
			time.Sleep(wait)
		}
	}
	w.lastSend = time.Now()
	err := safeSend(w.inst.ch, text)
	r.mu.Lock()
	w.q.lastSendAt = time.Now()
	if err != nil {
		w.q.lastErr, w.q.lastErrAt = err.Error(), time.Now()
	}
	r.mu.Unlock()
	if err != nil {
		logf("%s: %v", w.inst.cfg.Name, err)
	}
	return err
}

// safeSend turns a panicking channel implementation into a send failure.
func safeSend(c channel.Channel, text string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("channel panicked: %v", p)
		}
	}()
	return c.Send(text)
}

// housekeepingLocked rotates the alerts file and every file channel's sent log
// when due, and prunes the archives. It runs under mu, once per round.
func (r *Resident) housekeepingLocked() {
	if !r.sett.Rotate {
		return
	}
	err := func() error {
		if err := r.rotateSourceLocked(); err != nil {
			return err
		}
		if err := pruneArchives(r.alertsFile, r.sett.RetainDays, r.sett.Compress); err != nil {
			return err
		}
		for _, path := range r.sentLogPathsLocked() {
			if _, _, _, err := rotateDue(path, r.sett.RotateMaxBytes, nil); err != nil {
				return err
			}
			if err := pruneArchives(path, r.sett.RetainDays, r.sett.Compress); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		logf("housekeeping error: %v", err)
	}
}

// rotateSourceLocked rotates the alerts file when due. Like the one-shot run,
// it rotates only when the cursor sits at EOF; any tail a writer appended
// between the stat and the rename is drained into the queues before the cursor
// is reset, so the round's save covers the tail, the queues and the cursor
// together.
func (r *Resident) rotateSourceLocked() error {
	guard := func(fi os.FileInfo) bool { return inodeOf(fi) == r.cursor.Inode && fi.Size() == r.cursor.Offset }
	target, inode, rotated, err := rotateDue(r.alertsFile, r.sett.RotateMaxBytes, guard)
	if err != nil || !rotated {
		return err
	}
	for _, l := range readFrom(target, r.cursor.Offset, inode) {
		r.processLineLocked(l)
	}
	r.cursor = cursor{}
	r.dirty = true
	ensureAlertsFile(r.alertsFile)
	return nil
}

// sentLogPathsLocked lists the files the enabled file channels append to.
func (r *Resident) sentLogPathsLocked() []string {
	var out []string
	seen := map[string]bool{}
	for _, inst := range r.order {
		if inst.ch == nil {
			continue
		}
		if f, ok := inst.ch.(*channel.File); ok && !seen[f.Path()] {
			seen[f.Path()] = true
			out = append(out, f.Path())
		}
	}
	return out
}

// saveLocked writes the whole state — cursor, queues, aggregate state — as one
// versioned document.
func (r *Resident) saveLocked() error {
	st := &v1State{
		Version:             stateVersion,
		ConsecutiveFailures: r.consec,
		Retry:               map[string]*v1Queue{},
		Aggregate:           r.aggState,
	}
	st.cursor = r.cursor
	for fp, q := range r.queues {
		if len(q.items) == 0 {
			continue
		}
		st.Retry[fp] = &v1Queue{ID: q.idNum, Queue: q.items}
	}
	return saveResidentState(r.stateFile, st)
}

// persistLocked saves the state when something changed, recording the
// outcome the status shows. It runs under mu, and it is what both the round
// and the web-triggered queue cleanup go through, so a save either lands
// whole or is retried by the next round.
func (r *Resident) persistLocked() {
	if !r.dirty {
		return
	}
	if err := r.saveLocked(); err != nil {
		r.lastPersistErr = err.Error()
		logf("cannot save state %s: %v (will retry next round)", r.stateFile, err)
		return
	}
	r.lastPersistErr = ""
	r.lastPersist = r.nowFn()
	r.dirty = false
}

// DropOrphans deletes every queue whose fingerprint no longer matches a
// configured channel — the backlog an import, a restore or an edit left
// behind. The caller shows the operator the counts first and confirms (spec:
// 清理受影响积压前提示数量并要求确认); the return value is how many messages
// went away.
func (r *Resident) DropOrphans() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for fp, q := range r.queues {
		if _, ok := r.insts[fp]; ok {
			continue
		}
		for i := range q.items {
			traceOutcome(q.items[i].Traces, "queue", "dropped: the channel was removed or changed")
		}
		n += len(q.items)
		delete(r.queues, fp)
	}
	if n > 0 {
		r.dirty = true
	}
	r.persistLocked()
	return n
}

// CountBacklog reports how many queued items the named channel instances
// hold — every queue keyed by one of their numeric ids, orphans included.
// This is the number an import or restore preview shows: none of these
// queues survives the change, so every item in them is affected. It runs
// under mu and is safe next to a running sender.
func (r *Resident) CountBacklog(ids []int) (int, error) {
	want := map[int]bool{}
	for _, id := range ids {
		want[id] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, q := range r.queues {
		if want[q.idNum] {
			n += len(q.items)
		}
	}
	return n, nil
}

// ClearChangedBacklog drops the backlog an applied import or restore confirmed
// away: for the named instance ids only, every queue whose fingerprint is no
// longer the one the current configuration builds — the old targets the
// preview counted. The queue that does match the confirmed configuration (the
// same numeric id already delivering to its new target) keeps its items, and
// no other channel's queue is touched, so a confirm never clears more than
// what was shown. It works whatever the reload timing is: before the sender's
// next round the old queue is still a configured one, after the round it is an
// orphan — in both cases its fingerprint differs from the current set's, and
// in neither can it deliver anywhere.
//
// The clear persists before it returns, so a crash cannot resurrect what the
// operator confirmed away. The return is how many items went away.
func (r *Resident) ClearChangedBacklog(ids []int) (int, error) {
	want := map[int]bool{}
	for _, id := range ids {
		want[id] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := map[int]string{}
	for _, c := range r.store.Current().Channels {
		kept[c.ID] = channelFingerprint(c)
	}
	n := 0
	for fp, q := range r.queues {
		if !want[q.idNum] || kept[q.idNum] == fp {
			continue
		}
		for i := range q.items {
			traceOutcome(q.items[i].Traces, "queue", "dropped: the confirmed import or restore replaced this target")
		}
		n += len(q.items)
		delete(r.queues, fp)
	}
	if n > 0 {
		r.dirty = true
	}
	r.persistLocked()
	return n, nil
}

// loadLocation resolves a timezone name; empty is none (times as written).
func loadLocation(name string) (*time.Location, error) {
	if name == "" {
		return nil, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("tz: %v", err)
	}
	return loc, nil
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}
