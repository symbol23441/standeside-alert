package alertwriter

// Optional: a log/slog handler that turns error logs into alerts. Copy this file together
// with alertwriter.go, or leave it out.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// SlogOptions configures NewSlogHandler. The zero value is usable.
type SlogOptions struct {
	// Level is the minimum level that becomes an alert. Default slog.LevelError.
	Level slog.Leveler
	// Kind is the alert kind. Default "log".
	Kind string
	// MaxPerMinute caps alerts per minute. The excess is counted and reported in one
	// "<Kind>_suppressed" alert when the minute ends. Default 10; negative means no cap.
	MaxPerMinute int
}

// NewSlogHandler returns a slog.Handler that emits one alert per record at or above
// opts.Level, with fields msg, level and the record's attributes (groups flattened to
// "group.key"). w nil means the default writer. opts may be nil.
//
// It only handles alert-worthy records, so use it next to your normal handler, e.g. with a
// small handler that forwards each record to both. Handle never returns an error and never
// blocks; attribute values are snapshotted as in Writer.Emit, and LogValuer.LogValue runs on
// the caller's goroutine as with any slog handler.
func NewSlogHandler(w *Writer, opts *SlogOptions) slog.Handler {
	return newSlogHandler(w, opts, time.Minute)
}

func newSlogHandler(w *Writer, opts *SlogOptions, window time.Duration) slog.Handler {
	h := &slogHandler{w: w, level: slog.LevelError, kind: "log"}
	perMin := 10
	if opts != nil {
		if opts.Level != nil {
			h.level = opts.Level
		}
		if opts.Kind != "" {
			h.kind = opts.Kind
		}
		if opts.MaxPerMinute != 0 {
			perMin = opts.MaxPerMinute
		}
	}
	h.lim = &limiter{max: perMin, window: window, report: func(n int) {
		h.writer().Emit(h.kind+"_suppressed", "count", n,
			"msg", fmt.Sprintf("%d log record(s) over the limit of %d per %s were not sent as alerts", n, perMin, window))
	}}
	return h
}

type slogHandler struct {
	w      *Writer
	level  slog.Leveler
	kind   string
	attrs  []any  // flattened name/value pairs from WithAttrs
	prefix string // open groups, "a.b."
	lim    *limiter
}

func (h *slogHandler) writer() *Writer {
	if h.w != nil {
		return h.w
	}
	return Default()
}

func (h *slogHandler) Enabled(_ context.Context, l slog.Level) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return l >= h.level.Level()
}

func (h *slogHandler) Handle(_ context.Context, r slog.Record) error {
	defer func() { _ = recover() }()
	if r.Level < h.level.Level() || !h.lim.allow() {
		return nil
	}
	kv := make([]any, 0, 4+len(h.attrs)+2*r.NumAttrs())
	kv = append(kv, "msg", r.Message, "level", r.Level.String())
	kv = append(kv, h.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		kv = appendAttr(kv, h.prefix, a)
		return true
	})
	h.writer().Emit(h.kind, kv...)
	return nil
}

func (h *slogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	defer func() { _ = recover() }()
	c := *h
	c.attrs = append([]any(nil), h.attrs...)
	for _, a := range as {
		c.attrs = appendAttr(c.attrs, h.prefix, a)
	}
	return &c
}

func (h *slogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.prefix = h.prefix + name + "."
	return &c
}

func appendAttr(kv []any, prefix string, a slog.Attr) []any {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return kv
	}
	switch v := a.Value; v.Kind() {
	case slog.KindGroup:
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, g := range v.Group() {
			kv = appendAttr(kv, p, g)
		}
		return kv
	case slog.KindString:
		return append(kv, prefix+a.Key, v.String())
	case slog.KindInt64:
		return append(kv, prefix+a.Key, v.Int64())
	case slog.KindUint64:
		return append(kv, prefix+a.Key, v.Uint64())
	case slog.KindFloat64:
		return append(kv, prefix+a.Key, v.Float64())
	case slog.KindBool:
		return append(kv, prefix+a.Key, v.Bool())
	case slog.KindDuration:
		return append(kv, prefix+a.Key, v.Duration())
	case slog.KindTime:
		return append(kv, prefix+a.Key, v.Time())
	default:
		return append(kv, prefix+a.Key, v.Any())
	}
}

// limiter allows max records per fixed window and reports the excess once the window ends.
type limiter struct {
	max    int
	window time.Duration
	report func(n int)

	mu         sync.Mutex
	start      time.Time
	n          int
	suppressed int
	scheduled  bool
}

func (l *limiter) allow() bool {
	if l.max < 0 {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.start) >= l.window {
		l.start, l.n = now, 0
	}
	if l.n < l.max {
		l.n++
		return true
	}
	l.suppressed++
	if !l.scheduled {
		l.scheduled = true
		time.AfterFunc(l.start.Add(l.window).Sub(now), l.flush)
	}
	return false
}

func (l *limiter) flush() {
	defer func() { _ = recover() }()
	l.mu.Lock()
	n := l.suppressed
	l.suppressed, l.scheduled = 0, false
	l.mu.Unlock()
	if n > 0 {
		l.report(n)
	}
}
