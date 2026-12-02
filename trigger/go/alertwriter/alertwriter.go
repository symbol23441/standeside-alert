// Package alertwriter is an asynchronous writer for the standeside-alert file.
//
// Standard library only. Import standeside-alert/trigger/go/alertwriter, or copy
// alertwriter.go (and slog.go if you want the log/slog handler) into your module and
// change the package line; no other files are needed.
//
//	alertwriter.Emit("verify_failed", "file", path, "size", 123) // process-wide default writer
//	alertwriter.Emit("job_failed", "job", id, "error", err)       // an error becomes err.Error()
//
//	w := alertwriter.New(alertwriter.Options{Src: "my-app"})      // or an explicit writer
//	w.Emit("lag_high", "seconds", 42)
//
// Go has no exit hook, so lines still queued when main returns are lost. Flush before exit:
//
//	func main() {
//		defer alertwriter.Flush(2 * time.Second)
//		...
//	}
//
// Flush waits only while writing works: if the file is currently unwritable it returns
// false at once, so exit is never delayed. Deferred calls do not run on os.Exit or
// log.Fatal; call Flush explicitly before those.
//
// # Guarantee: an alert never affects the caller
//
// Every exported function and method returns normally and quickly, whatever happens: odd
// arguments, a value whose String, Error or MarshalJSON panics, a nil *Writer, a missing or
// unwritable file, a full disk, a full queue. On the caller's goroutine Emit only takes a
// shallow snapshot of the arguments and offers it to a bounded channel without blocking.
// Encoding, writing the file and printing warnings happen on a background goroutine.
//
// The snapshot copies maps, slices and arrays (at most 1000 elements each, 16 levels deep),
// so changing them after Emit is safe. Strings, numbers, bools, nil, []byte, time.Time and
// time.Duration are taken by value. Any other value is converted on the caller's goroutine,
// and that is the only caller code Emit runs: an error becomes Error(), a json.Marshaler
// its MarshalJSON output, a fmt.Stringer String(), anything else (structs, pointers) its
// encoding/json form. Prefer passing basic values over objects with expensive methods.
//
// Every line carries ts (UTC, milliseconds), src, kind, host, pid, followed by the caller's
// fields in the order given. A caller field with the same name overrides the default.
//
// The worker appends one line per write(2) on an O_APPEND descriptor, which keeps lines from
// different processes from interleaving, and reopens the file for every batch so a rotation
// by rename is followed. If the file cannot be written, lines stay queued and are retried
// with backoff. Alerts are dropped (counted, then reported in one alert_writer_dropped line
// once writing works again) when the queue is full or the alert file is over its size cap.
// A line over the line cap is replaced by a short truncated record.
package alertwriter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Version of this file. Callers copy the source, so compare this with the copy in
// standeside-alert to know whether yours is current. Bumped on every change.
const Version = "1.0.0"

// DefaultPath is the alert file used when neither Options.Path nor ALERTS_FILE is set.
const DefaultPath = "/var/log/alerts/alerts.ndjson"

const (
	maxElements = 1000
	maxDepth    = 16
	maxNodes    = 100000 // per Emit, so nested 1000-element containers cannot stall the caller
	headRunes   = 4000
	batchMax    = 1000
)

// Options configures New. Zero fields take the defaults described on each field.
type Options struct {
	// Path is the alert file. Default: env ALERTS_FILE, else DefaultPath.
	Path string
	// Src is the writer name put in every line. Default: env ALERT_SRC, else the program name.
	Src string
	// Host is put in every line. Default: env ALERT_HOST, else os.Hostname() (no DNS).
	Host string
	// QueueSize bounds the queue; alerts beyond it are dropped and counted. Default 10000.
	QueueSize int
	// MaxLineBytes: longer lines become a truncated record. Default: env ALERT_LINE_MAX_BYTES,
	// else 64 KB. At least 1024.
	MaxLineBytes int
	// MaxFileBytes: drop (and count) while the file is at least this big. Default: env
	// ALERT_FILE_MAX_BYTES, else 1 GB.
	MaxFileBytes int64
}

// Writer queues alerts and appends them to the alert file from a background goroutine.
// All methods are safe for concurrent use and never panic, also on a nil *Writer.
type Writer struct {
	path    string
	src     string
	host    string // given; empty means resolve on the worker
	pid     int
	maxLine int
	maxFile int64

	q    chan rec
	stop chan struct{} // closed by Close
	done chan struct{} // closed when the worker exits

	// Records accepted into the queue / finished (written or given up). Flush compares them.
	enqueued atomic.Int64
	finished atomic.Int64
	dropped  atomic.Int64
	healthy  atomic.Bool // false while the last write attempt failed
	closing  atomic.Bool
	inflight atomic.Int64 // offers between their closing check and their send
	stopOnce sync.Once

	mu       sync.Mutex
	progress chan struct{} // closed and replaced by the worker after every batch

	lastErr time.Time // worker only
}

type field struct {
	key string
	val any
}

// rec is a queued alert: a snapshot of the fields, or an already serialised line.
type rec struct {
	kind   string
	ts     time.Time
	fields []field
	raw    string
	isRaw  bool
}

var errFileFull = errors.New("file full")

// New starts a writer. Never panics; if the writer cannot be set up it drops everything.
func New(o Options) (w *Writer) {
	defer func() {
		if recover() != nil {
			w = &Writer{}
		}
	}()
	w = &Writer{
		path:     firstNonEmpty(o.Path, os.Getenv("ALERTS_FILE"), DefaultPath),
		src:      firstNonEmpty(o.Src, os.Getenv("ALERT_SRC"), progName(), "go"),
		host:     firstNonEmpty(o.Host, os.Getenv("ALERT_HOST")),
		pid:      os.Getpid(),
		maxLine:  o.MaxLineBytes,
		maxFile:  o.MaxFileBytes,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		progress: make(chan struct{}),
	}
	if w.maxLine <= 0 {
		w.maxLine = int(envInt("ALERT_LINE_MAX_BYTES", 64*1024))
	}
	w.maxLine = max(w.maxLine, 1024)
	if w.maxFile <= 0 {
		w.maxFile = envInt("ALERT_FILE_MAX_BYTES", 1<<30)
	}
	size := o.QueueSize
	if size <= 0 {
		size = 10000
	}
	w.q = make(chan rec, min(size, 1_000_000))
	w.healthy.Store(true)
	go w.run()
	return w
}

// ------------------------------------------------------------------ public API

// Emit queues one alert. kv are alternating field names and values:
// Emit("verify_failed", "file", f, "size", 123). A name that is not a string is formatted
// with fmt, an odd last value is kept as "_odd_argument", an empty kind becomes "unknown".
// Never blocks, never panics. Returns false if the alert was dropped.
func (w *Writer) Emit(kind string, kv ...any) (ok bool) {
	if w == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			w.dropped.Add(1)
			ok = false
		}
	}()
	if kind == "" {
		kind = "unknown"
	}
	return w.offer(rec{kind: kind, ts: time.Now(), fields: pairs(kv)})
}

// EmitRaw queues an already serialised JSON object. It must be a single line; a line with
// an embedded newline is dropped because it would split into several broken lines.
// The content is not validated. Never blocks, never panics.
func (w *Writer) EmitRaw(line string) (ok bool) {
	if w == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	for i := 0; i < len(line); i++ {
		if line[i] == '\n' || line[i] == '\r' {
			w.dropped.Add(1)
			return false
		}
	}
	return w.offer(rec{raw: line, isRaw: true})
}

// Flush waits until everything queued before the call is written, or timeout passes.
// Returns false at once, without waiting, while the file is unwritable. Never panics.
func (w *Writer) Flush(timeout time.Duration) (ok bool) {
	if w == nil || w.q == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	deadline := time.Now().Add(timeout)
	target := w.enqueued.Load()
	for {
		w.mu.Lock()
		ch := w.progress
		w.mu.Unlock()
		if w.finished.Load() >= target {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 || !w.healthy.Load() {
			return false
		}
		t := time.NewTimer(min(left, 50*time.Millisecond))
		select {
		case <-ch:
		case <-t.C:
		case <-w.done:
			t.Stop()
			return w.finished.Load() >= target
		}
		t.Stop()
	}
}

// Close flushes for up to timeout (not at all while unwritable), then stops the worker and
// waits, within what is left of timeout, for it to write what other goroutines emitted
// meanwhile. Later Emits are dropped. Returns true if everything accepted before Close
// returned is in the file. Never panics.
func (w *Writer) Close(timeout time.Duration) (ok bool) {
	if w == nil || w.q == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if w.closing.Load() {
		return w.Flush(0)
	}
	deadline := time.Now().Add(timeout)
	ok = w.Flush(timeout)
	w.stopOnce.Do(func() {
		w.closing.Store(true)
		for w.inflight.Load() > 0 { // offers never block, so this is a few instructions at most
			runtime.Gosched()
		}
		close(w.stop)
	})
	if !ok {
		return false
	}
	// Emits racing with Close may have been accepted after Flush took its target; the
	// worker drains them before it exits (and gives up at once if writing fails).
	t := time.NewTimer(max(time.Until(deadline), 0))
	defer t.Stop()
	select {
	case <-w.done:
		return w.finished.Load() >= w.enqueued.Load()
	case <-t.C:
		return false
	}
}

// Dropped returns the number of alerts dropped since the last alert_writer_dropped line.
func (w *Writer) Dropped() int64 {
	if w == nil {
		return 0
	}
	return w.dropped.Load()
}

// ------------------------------------------------------------------ default writer

var (
	defMu sync.Mutex
	def   atomic.Pointer[Writer]
)

// Default returns the process-wide writer configured from the environment, creating it on
// first use (and again after it was closed). Never panics.
func Default() *Writer {
	if w := def.Load(); w != nil && !w.closing.Load() {
		return w
	}
	defMu.Lock()
	defer defMu.Unlock()
	if w := def.Load(); w != nil && !w.closing.Load() {
		return w
	}
	w := New(Options{})
	def.Store(w)
	return w
}

// Emit queues one alert on the default writer. See Writer.Emit.
func Emit(kind string, kv ...any) bool {
	return Default().Emit(kind, kv...)
}

// EmitRaw queues a one-line JSON object on the default writer. See Writer.EmitRaw.
func EmitRaw(line string) bool {
	return Default().EmitRaw(line)
}

// Flush flushes the default writer, if it was ever used. See Writer.Flush.
func Flush(timeout time.Duration) bool {
	if w := def.Load(); w != nil {
		return w.Flush(timeout)
	}
	return true
}

// ------------------------------------------------------------------ caller goroutine

func (w *Writer) offer(r rec) bool {
	// Close waits for inflight to drain after setting closing, so a record that passed the
	// check below always reaches the queue before the worker is told to stop.
	w.inflight.Add(1)
	defer w.inflight.Add(-1)
	if w.q == nil || w.closing.Load() {
		w.dropped.Add(1)
		return false
	}
	// Count before sending so Flush never sees finished > enqueued for a record in flight.
	w.enqueued.Add(1)
	select {
	case w.q <- r:
		return true
	default:
		w.enqueued.Add(-1)
		w.dropped.Add(1)
		return false
	}
}

// pairs snapshots alternating names and values. Later duplicates replace earlier values in
// the earlier position.
func pairs(kv []any) []field {
	s := snapper{budget: maxNodes}
	out := make([]field, 0, min(len(kv)/2+1, maxElements+1))
	idx := make(map[string]int, len(out))
	set := func(k string, v any) {
		if i, ok := idx[k]; ok {
			out[i].val = v
			return
		}
		idx[k] = len(out)
		out = append(out, field{k, v})
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if len(out) >= maxElements {
			set("_truncated_fields", (len(kv)-i)/2)
			return out
		}
		set(s.key(kv[i]), s.elem(kv[i+1], -1))
	}
	if len(kv)%2 != 0 && len(out) < maxElements {
		set("_odd_argument", s.elem(kv[len(kv)-1], -1))
	}
	return out
}

// snapper takes the shallow, bounded copy. Its results contain only strings, numbers,
// bools, nil, json.RawMessage, map[string]any and []any, so encoding them later never runs
// caller code.
type snapper struct {
	budget int
}

func (s *snapper) key(k any) (out string) {
	defer func() {
		if recover() != nil {
			out = fmt.Sprintf("<key failed: %T>", k)
		}
	}()
	if str, ok := k.(string); ok {
		return str
	}
	return fmt.Sprint(k)
}

func (s *snapper) elem(v any, depth int) (out any) {
	defer func() {
		if r := recover(); r != nil {
			out = fmt.Sprintf("<unserialisable: %T>", v)
		}
	}()
	return s.value(v, depth+1)
}

func (s *snapper) value(v any, depth int) any {
	if s.budget--; s.budget < 0 {
		return "<truncated>"
	}
	switch x := v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr:
		return x
	case float64:
		return finite(x)
	case float32:
		return finite(float64(x))
	case []byte:
		return string(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case time.Duration:
		return x.String()
	case error:
		return x.Error()
	case json.Marshaler:
		return s.marshal(x)
	case fmt.Stringer:
		return x.String()
	}
	if depth >= maxDepth {
		return "<max depth>"
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		m := make(map[string]any, min(rv.Len(), maxElements+1))
		it := rv.MapRange()
		for n := 0; it.Next(); n++ {
			if n >= maxElements {
				m["_truncated"] = true
				break
			}
			m[s.key(it.Key().Interface())] = s.elem(it.Value().Interface(), depth)
		}
		return m
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil
		}
		l := make([]any, 0, min(rv.Len(), maxElements+1))
		for i := 0; i < rv.Len(); i++ {
			if i >= maxElements {
				l = append(l, "<truncated>")
				break
			}
			l = append(l, s.elem(rv.Index(i).Interface(), depth))
		}
		return l
	case reflect.String:
		return rv.String()
	case reflect.Bool:
		return rv.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return rv.Uint()
	case reflect.Float32, reflect.Float64:
		return finite(rv.Float())
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
	}
	if b, err := marshal(v); err == nil {
		return json.RawMessage(b)
	}
	return fmt.Sprint(v) // channels, funcs, complex numbers, cycles
}

func (s *snapper) marshal(v any) any {
	b, err := marshal(v)
	if err != nil {
		return fmt.Sprintf("<unserialisable: %T>", v)
	}
	return json.RawMessage(b)
}

// finite keeps NaN and ±Inf (not valid JSON) as strings, spelled as Python does.
func finite(f float64) any {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return f
}

// ------------------------------------------------------------------ worker goroutine

func (w *Writer) run() {
	defer close(w.done)
	if w.host == "" {
		w.host, _ = os.Hostname() // uname/sysctl, no DNS
	}
	var pending []string
	backoff := 100 * time.Millisecond
	for {
		if len(pending) == 0 {
			var r rec
			select {
			case r = <-w.q:
			case <-w.stop:
				select {
				case r = <-w.q:
				default:
					return
				}
			}
			recs := []rec{r}
		drain:
			for len(recs) < batchMax {
				select {
				case r = <-w.q:
					recs = append(recs, r)
				default:
					break drain
				}
			}
			for _, r := range recs {
				if line, ok := w.toLine(r); ok {
					pending = append(pending, line)
				} else {
					w.dropped.Add(1)
					w.finished.Add(1)
				}
			}
			if len(pending) == 0 {
				w.signal()
				continue
			}
		}
		err := w.writeAll(&pending)
		switch {
		case err == nil:
			w.healthy.Store(true)
			backoff = 100 * time.Millisecond
		case errors.Is(err, errFileFull):
			w.healthy.Store(true) // writable, just over the cap: do not hold up Flush/Close
			w.dropped.Add(int64(len(pending)))
			w.finished.Add(int64(len(pending)))
			w.report(fmt.Sprintf("alert file %s is over %d bytes (dispatcher not draining?); dropping %d alert(s)",
				w.path, w.maxFile, len(pending)), false)
			pending = nil
		default:
			w.healthy.Store(false)
			w.report(fmt.Sprintf("cannot write %s: %v", w.path, err), false)
			if w.closing.Load() {
				w.signal()
				if lost := len(pending) + len(w.q); lost > 0 {
					w.report(fmt.Sprintf("closed with %d unwritten alert(s)", lost), true)
				}
				return
			}
			t := time.NewTimer(backoff)
			select {
			case <-t.C:
			case <-w.stop:
				t.Stop()
			}
			backoff = min(backoff*2, 5*time.Second)
		}
		w.signal()
	}
}

// signal wakes every Flush waiting for progress.
func (w *Writer) signal() {
	w.mu.Lock()
	close(w.progress)
	w.progress = make(chan struct{})
	w.mu.Unlock()
}

// toLine serialises one record; false if it cannot be serialised at all.
func (w *Writer) toLine(r rec) (line string, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if r.isRaw {
		return r.raw, true
	}
	b := w.encode(r.kind, r.ts, r.fields)
	if len(b) <= w.maxLine {
		return string(b), true
	}
	small := w.encode(r.kind, r.ts, []field{
		{"_truncated", true},
		{"_original_bytes", len(b)},
		{"head", head(b, headRunes)},
	})
	return string(small), true
}

// encode writes ts, src, kind, host, pid, then fields; a field named like a default
// replaces it in place.
func (w *Writer) encode(kind string, ts time.Time, fields []field) []byte {
	all := make([]field, 0, 5+len(fields))
	all = append(all, field{"ts", ts.UTC().Format("2006-01-02T15:04:05.000Z")}, field{"src", w.src}, field{"kind", kind})
	if w.host != "" {
		all = append(all, field{"host", w.host})
	}
	all = append(all, field{"pid", w.pid})
	nBase := len(all)
outer:
	for _, f := range fields {
		for i := 0; i < nBase; i++ {
			if all[i].key == f.key {
				all[i].val = f.val
				continue outer
			}
		}
		all = append(all, f)
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range all {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := marshal(f.key)
		buf.Write(k)
		buf.WriteByte(':')
		v, err := marshal(f.val)
		if err != nil {
			v, _ = marshal(fmt.Sprintf("<unserialisable: %T>", f.val))
		}
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// writeAll appends each pending line with one write(2), removing lines as they land.
func (w *Writer) writeAll(pending *[]string) error {
	// Open per batch, not once for the lifetime: after the dispatcher rotates the file by
	// rename, a long-lived descriptor would keep writing into the archived file.
	f, err := os.OpenFile(w.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	if n := w.dropped.Swap(0); n > 0 {
		b := w.encode("alert_writer_dropped", time.Now(), []field{{"count", n}})
		m, err := writeLine(f, string(b))
		if err != nil {
			w.dropped.Add(n)
			return err
		}
		size += m
	}
	for len(*pending) > 0 {
		if size >= w.maxFile {
			return errFileFull
		}
		m, err := writeLine(f, (*pending)[0])
		if err != nil {
			return err
		}
		size += m
		*pending = (*pending)[1:]
		w.finished.Add(1)
	}
	return nil
}

func writeLine(f *os.File, line string) (int64, error) {
	data := make([]byte, 0, len(line)+1)
	data = append(append(data, line...), '\n')
	// A regular file only short-writes when the disk is full; os.File then reports an error.
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = fmt.Errorf("short write (%d bytes left)", len(data)-n)
	}
	return int64(n), err
}

// report prints a warning, at most once a minute unless always. Worker goroutine only, so a
// blocked stderr can never stall the caller.
func (w *Writer) report(msg string, always bool) {
	defer func() { _ = recover() }()
	now := time.Now()
	if always || w.lastErr.IsZero() || now.Sub(w.lastErr) >= time.Minute {
		w.lastErr = now
		fmt.Fprintf(os.Stderr, "[alert-writer] %s\n", msg)
	}
}

// ------------------------------------------------------------------ helpers

// marshal is json.Marshal without HTML escaping, like Python's json.dumps.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// head returns the first n characters of b as a string.
func head(b []byte, n int) string {
	i := 0
	for c := 0; c < n && i < len(b); c++ {
		_, size := utf8.DecodeRune(b[i:])
		i += size
	}
	return string(b[:i])
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func progName() string {
	if len(os.Args) == 0 || os.Args[0] == "" {
		return ""
	}
	return filepath.Base(os.Args[0])
}

func envInt(key string, def int64) int64 {
	v, err := strconv.ParseInt(os.Getenv(key), 10, 64)
	if err != nil || v <= 0 {
		return def
	}
	return v
}
