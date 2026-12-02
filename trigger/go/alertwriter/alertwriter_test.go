package alertwriter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitFlush polls: Flush returns false at once while the file is unwritable.
func waitFlush(w *Writer, total time.Duration) bool {
	end := time.Now().Add(total)
	for time.Now().Before(end) {
		if w.Flush(200 * time.Millisecond) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func rawLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func lines(t *testing.T, path string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range rawLines(t, path) {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

func newW(t *testing.T, o Options) (*Writer, string) {
	t.Helper()
	if o.Path == "" {
		o.Path = filepath.Join(t.TempDir(), "alerts.ndjson")
	}
	w := New(o)
	t.Cleanup(func() { w.Close(0) })
	return w, o.Path
}

func TestFormatAndFieldOrder(t *testing.T) {
	w, path := newW(t, Options{Src: "unit", Host: "h1"})
	if !w.Emit("verify_failed", "file", "a\nb<&>", "n", 3, "nested", map[string]any{"x": []int{1, 2}}) {
		t.Fatal("emit dropped")
	}
	if !w.Flush(2 * time.Second) {
		t.Fatal("flush")
	}
	ls := rawLines(t, path)
	if len(ls) != 1 {
		t.Fatalf("lines: %q", ls)
	}
	re := regexp.MustCompile(`^\{"ts":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z","src":"unit","kind":"verify_failed","host":"h1","pid":` +
		strconv.Itoa(os.Getpid()) + `,"file":"a\\nb<&>","n":3,"nested":\{"x":\[1,2\]\}\}$`)
	if !re.MatchString(ls[0]) {
		t.Fatalf("line %s", ls[0])
	}
}

func TestOverrideDefaultsInPlace(t *testing.T) {
	w, path := newW(t, Options{Src: "unit", Host: "h1"})
	w.Emit("k", "x", 1, "src", "other", "x", 2)
	w.Flush(2 * time.Second)
	l := rawLines(t, path)[0]
	if !strings.Contains(l, `"src":"other","kind":"k","host":"h1"`) || !strings.HasSuffix(l, `,"x":2}`) {
		t.Fatal(l)
	}
}

func TestHostDefaultsToHostname(t *testing.T) {
	t.Setenv("ALERT_HOST", "")
	w, path := newW(t, Options{})
	w.Emit("k")
	w.Flush(2 * time.Second)
	want, _ := os.Hostname()
	if got := lines(t, path)[0]["host"]; got != want {
		t.Fatalf("host %v, want %v", got, want)
	}
}

type bombStringer struct{}

func (bombStringer) String() string { panic("String boom") }

type bombJSON struct{}

func (bombJSON) MarshalJSON() ([]byte, error) { panic("MarshalJSON boom") }

type badJSON struct{}

func (badJSON) MarshalJSON() ([]byte, error) { return []byte("{not json"), nil }

type bombErr struct{}

func (*bombErr) Error() string { panic("Error boom") }

type level int

func (l level) String() string { return "level" + strconv.Itoa(int(l)) }

type point struct {
	X, Y int
	Tag  string `json:"tag"`
}

func TestOddValuesNeverPanic(t *testing.T) {
	w, path := newW(t, Options{})
	cyclic := map[string]any{}
	cyclic["me"] = cyclic
	var nilErr *bombErr
	ok := w.Emit("odd",
		"err", errors.New("boom"),
		"nan", math.NaN(), "inf", math.Inf(-1),
		"bytes", []byte("hi"),
		"stringer", bombStringer{}, "marshaler", bombJSON{}, "bad_json", badJSON{},
		"nil_err", nilErr, "error_panics", &bombErr{},
		"ch", make(chan int), "fn", func() {},
		"cyclic", cyclic,
		"big", make([]int, 5000),
		"enum", level(3),
		"dur", 1500*time.Millisecond,
		"time", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		"struct", point{1, 2, "t"}, "ptr", &point{3, 4, "u"}, "nilptr", (*point)(nil),
		"raw", json.RawMessage(`{"a": 1}`),
		42, "non-string key",
		"odd")
	if !ok {
		t.Fatal("dropped")
	}
	if !w.Flush(2 * time.Second) {
		t.Fatal("flush")
	}
	r := lines(t, path)[0]
	want := map[string]any{
		"err": "boom", "nan": "nan", "inf": "-inf", "bytes": "hi",
		"stringer":  "<unserialisable: alertwriter.bombStringer>",
		"marshaler": "<unserialisable: alertwriter.bombJSON>",
		"bad_json":  "<unserialisable: alertwriter.badJSON>",
		"nil_err":   "<unserialisable: *alertwriter.bombErr>",
		"enum":      "level3", "dur": "1.5s", "time": "2026-01-02T03:04:05Z",
		"42": "non-string key", "_odd_argument": "odd", "nilptr": nil,
	}
	for k, v := range want {
		if r[k] != v {
			t.Errorf("%s = %#v, want %#v", k, r[k], v)
		}
	}
	if s := fmt.Sprint(r["struct"]); s != "map[X:1 Y:2 tag:t]" {
		t.Errorf("struct %s", s)
	}
	if s := fmt.Sprint(r["raw"]); s != "map[a:1]" {
		t.Errorf("raw %s", s)
	}
	if big := r["big"].([]any); len(big) != maxElements+1 || big[maxElements] != "<truncated>" {
		t.Errorf("big len %d", len(big))
	}
	if !strings.Contains(fmt.Sprint(r["cyclic"]), "<max depth>") {
		t.Errorf("cyclic %v", r["cyclic"])
	}
}

func TestNilAndZeroWritersNeverPanic(t *testing.T) {
	var nw *Writer
	var zw Writer
	for _, w := range []*Writer{nw, &zw} {
		if w.Emit("k") || w.EmitRaw("{}") || w.Flush(time.Second) || w.Close(time.Second) {
			t.Fatal("expected false")
		}
		_ = w.Dropped()
	}
	// A nil writer in the slog handler means the default writer.
	t.Setenv("ALERTS_FILE", filepath.Join(t.TempDir(), "alerts.ndjson"))
	if old := def.Swap(nil); old != nil {
		old.Close(0)
	}
	t.Cleanup(func() { Default().Close(0) })
	_ = NewSlogHandler(nw, nil).Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelError, "x", 0))
	if !Flush(2 * time.Second) {
		t.Fatal("flush")
	}
}

func TestSnapshotIsTakenOnCaller(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "later")
	path := filepath.Join(sub, "alerts.ndjson")
	w, _ := newW(t, Options{Path: path})
	m := map[string]any{"v": 1}
	s := []int{1}
	w.Emit("k", "m", m, "s", s)
	m["v"] = 2 // must not race with the worker (go test -race) nor show up in the line
	s[0] = 2
	os.Mkdir(sub, 0o755)
	if !waitFlush(w, 10*time.Second) {
		t.Fatal("flush")
	}
	r := lines(t, path)[0]
	if fmt.Sprint(r["m"], r["s"]) != "map[v:1] [1]" {
		t.Fatal(r)
	}
}

func TestEmitRawRejectsMultiline(t *testing.T) {
	w, path := newW(t, Options{})
	if w.EmitRaw("{\"a\":1}\n{\"b\":2}") {
		t.Fatal("multiline accepted")
	}
	if !w.EmitRaw(`{"a":1}`) {
		t.Fatal("dropped")
	}
	w.Flush(2 * time.Second)
	recs := lines(t, path)
	if len(recs) != 2 || recs[0]["kind"] != "alert_writer_dropped" || recs[0]["count"] != 1.0 || fmt.Sprint(recs[1]) != "map[a:1]" {
		t.Fatal(recs)
	}
}

func TestUnwritableThenRecoversInOrder(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "later")
	path := filepath.Join(sub, "alerts.ndjson")
	w, _ := newW(t, Options{Path: path})
	for i := range 5 {
		w.Emit("k", "i", i)
	}
	if w.Flush(300 * time.Millisecond) {
		t.Fatal("flush true while directory missing")
	}
	os.Mkdir(sub, 0o755)
	if !waitFlush(w, 10*time.Second) {
		t.Fatal("not recovered")
	}
	var got []any
	for _, r := range lines(t, path) {
		got = append(got, r["i"])
	}
	if fmt.Sprint(got) != "[0 1 2 3 4]" {
		t.Fatal(got)
	}
}

func TestQueueFullDropsAndReports(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "later")
	path := filepath.Join(sub, "alerts.ndjson")
	w, _ := newW(t, Options{Path: path, QueueSize: 3})
	accepted := 0
	for i := range 10 {
		if w.Emit("k", "i", i) {
			accepted++
		}
	}
	if accepted < 3 || accepted == 10 {
		t.Fatalf("accepted %d", accepted)
	}
	os.Mkdir(sub, 0o755)
	if !waitFlush(w, 10*time.Second) {
		t.Fatal("not recovered")
	}
	recs := lines(t, path)
	if recs[0]["kind"] != "alert_writer_dropped" || recs[0]["count"] != float64(10-accepted) || len(recs) != 1+accepted {
		t.Fatal(recs)
	}
}

func TestEmitIsNonBlocking(t *testing.T) {
	w, _ := newW(t, Options{Path: "/nonexistent-dir/x", QueueSize: 100000})
	t0 := time.Now()
	for i := range 20000 {
		w.Emit("k", "i", i, "e", errors.New("x"))
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatal(d)
	}
}

func TestFlushReturnsFastWhenUnwritable(t *testing.T) {
	w, _ := newW(t, Options{Path: "/nonexistent-dir/x"})
	for i := range 1000 {
		w.Emit("k", "i", i)
	}
	t0 := time.Now()
	if w.Flush(5 * time.Second) {
		t.Fatal("flush true")
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatal(d)
	}
	t0 = time.Now()
	w.Close(5 * time.Second)
	if d := time.Since(t0); d > time.Second {
		t.Fatal(d)
	}
}

func TestCloseFlushesAndDropsAfterwards(t *testing.T) {
	w, path := newW(t, Options{})
	for i := range 100 {
		w.Emit("k", "i", i)
	}
	if !w.Close(2 * time.Second) {
		t.Fatal("close")
	}
	if n := len(lines(t, path)); n != 100 {
		t.Fatal(n)
	}
	if w.Emit("after_close") {
		t.Fatal("accepted after close")
	}
}

// Every Emit accepted before Close returned true is in the file, including those that
// raced with Close from other goroutines.
func TestCloseWritesEmitsRacingWithIt(t *testing.T) {
	w, path := newW(t, Options{})
	var accepted atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if w.Emit("race", "g", g, "i", i) {
					accepted.Add(1)
				}
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	if !w.Close(5 * time.Second) {
		t.Fatal("close")
	}
	close(stop)
	wg.Wait()
	n := accepted.Load() // Emits after Close are refused, so this counts only earlier ones
	got := 0
	for _, r := range lines(t, path) {
		if r["kind"] == "race" {
			got++
		}
	}
	if int64(got) != n {
		t.Fatalf("accepted %d, written %d", n, got)
	}
}

func TestLineCapAndFileCap(t *testing.T) {
	w, path := newW(t, Options{MaxLineBytes: 2048, MaxFileBytes: 5000})
	w.Emit("huge", "blob", strings.Repeat("y", 100000))
	if !w.Flush(2 * time.Second) {
		t.Fatal("flush")
	}
	r := lines(t, path)[0]
	if r["_truncated"] != true || r["_original_bytes"].(float64) < 100000 || len([]rune(r["head"].(string))) != headRunes {
		t.Fatal(r)
	}
	for range 5 {
		w.Emit("fill", "blob", strings.Repeat("z", 1500))
	}
	w.Flush(2 * time.Second)
	st, _ := os.Stat(path)
	if st.Size() >= 5000+2048 {
		t.Fatal(st.Size())
	}
	if w.Dropped() == 0 {
		t.Fatal("nothing dropped")
	}
}

func TestRotationIsFollowed(t *testing.T) {
	w, path := newW(t, Options{})
	w.Emit("before")
	w.Flush(2 * time.Second)
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	w.Emit("after")
	w.Flush(2 * time.Second)
	if a, b := lines(t, path+".1"), lines(t, path); len(a) != 1 || a[0]["kind"] != "before" || len(b) != 1 || b[0]["kind"] != "after" {
		t.Fatal(a, b)
	}
}

func TestDefaultWriterUsesEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.ndjson")
	t.Setenv("ALERTS_FILE", path)
	t.Setenv("ALERT_SRC", "env-src")
	t.Setenv("ALERT_HOST", "env-host")
	if old := def.Swap(nil); old != nil {
		old.Close(0)
	}
	t.Cleanup(func() { Default().Close(0) })
	Emit("from_default", "x", 1)
	if !Flush(2 * time.Second) {
		t.Fatal("flush")
	}
	r := lines(t, path)[0]
	if r["src"] != "env-src" || r["host"] != "env-host" || r["kind"] != "from_default" {
		t.Fatal(r)
	}
}

func TestManyGoroutinesDoNotInterleave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.ndjson")
	pad := strings.Repeat("x", 3000)
	var wg sync.WaitGroup
	for p := range 4 { // separate writers = separate descriptors, as separate processes would have
		w := New(Options{Path: path, Src: "p" + strconv.Itoa(p)})
		var inner sync.WaitGroup
		for g := range 4 {
			inner.Add(1)
			go func() {
				defer inner.Done()
				for i := range 500 {
					for !w.Emit("load", "g", g, "i", i, "pad", pad) {
						time.Sleep(time.Millisecond)
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			inner.Wait()
			if !w.Close(30 * time.Second) {
				t.Error("close")
			}
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, r := range lines(t, path) {
		seen[fmt.Sprint(r["src"], r["g"], r["i"])] = true
	}
	if len(seen) != 4*4*500 {
		t.Fatal(len(seen))
	}
}

// TestProcessesDoNotInterleave re-runs this test binary as several writer processes.
func TestProcessesDoNotInterleave(t *testing.T) {
	if os.Getenv("ALERTWRITER_CHILD") != "" {
		return
	}
	path := filepath.Join(t.TempDir(), "alerts.ndjson")
	var cmds []*exec.Cmd
	for p := range 4 {
		c := exec.Command(os.Args[0], "-test.run=^TestChildProcess$")
		c.Env = append(os.Environ(), "ALERTWRITER_CHILD="+strconv.Itoa(p), "ALERTS_FILE="+path)
		c.Stderr = os.Stderr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, c)
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	f, _ := os.Open(path)
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	seen := map[string]bool{}
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("torn line: %v", err)
		}
		seen[fmt.Sprint(m["src"], m["g"], m["i"])] = true
	}
	if len(seen) != 4*4*500 {
		t.Fatal(len(seen))
	}
}

func TestChildProcess(t *testing.T) {
	id := os.Getenv("ALERTWRITER_CHILD")
	if id == "" {
		t.Skip("helper for TestProcessesDoNotInterleave")
	}
	w := New(Options{Src: "p" + id})
	pad := strings.Repeat("x", 3000)
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 500 {
				for !w.Emit("load", "g", g, "i", i, "pad", pad) {
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}
	wg.Wait()
	if !w.Flush(30 * time.Second) {
		t.Fatal("flush")
	}
}

func TestSlogHandlerLevelAndFields(t *testing.T) {
	w, path := newW(t, Options{})
	log := slog.New(NewSlogHandler(w, nil)).With("svc", "api").WithGroup("req")
	log.Info("not an alert", "id", 1)
	log.Error("db down", "id", 7, slog.Group("db", "host", "pg1"), "err", errors.New("refused"), "took", time.Second)
	slog.New(NewSlogHandler(w, &SlogOptions{Level: slog.LevelWarn, Kind: "warn_log"})).Warn("disk", "pct", 91.5)
	w.Flush(2 * time.Second)
	ls := rawLines(t, path)
	if len(ls) != 2 {
		t.Fatalf("%q", ls)
	}
	if !strings.Contains(ls[0], `"kind":"log",`) || !strings.HasSuffix(ls[0],
		`,"msg":"db down","level":"ERROR","svc":"api","req.id":7,"req.db.host":"pg1","req.err":"refused","req.took":"1s"}`) {
		t.Fatal(ls[0])
	}
	if r := lines(t, path)[1]; r["kind"] != "warn_log" || r["level"] != "WARN" || r["pct"] != 91.5 {
		t.Fatal(r)
	}
}

func TestSlogHandlerRateLimit(t *testing.T) {
	w, path := newW(t, Options{})
	log := slog.New(newSlogHandler(w, &SlogOptions{MaxPerMinute: 2}, 300*time.Millisecond))
	for i := range 5 {
		log.Error("boom", "i", i)
	}
	w.Flush(2 * time.Second)
	if n := len(lines(t, path)); n != 2 {
		t.Fatal(n)
	}
	time.Sleep(500 * time.Millisecond)
	log.Error("next window")
	w.Flush(2 * time.Second)
	var kinds []string
	for _, r := range lines(t, path) {
		kinds = append(kinds, fmt.Sprint(r["kind"], "/", r["count"], "/", r["msg"]))
	}
	if len(kinds) != 4 || !strings.HasPrefix(kinds[2], "log_suppressed/3/") || kinds[3] != "log/<nil>/next window" {
		t.Fatal(kinds)
	}
}
