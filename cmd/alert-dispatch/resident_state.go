package main

// The resident sender's state file: the v0.3.0 format, versioned so a later
// release can carry an upgrade path and an earlier one refuses to misread it.
// One file holds the cursor, every channel's retry queue, and the aggregate
// state, written atomically after every round that changed something:
//
//	{
//	  "version": 1,
//	  "inode": 6410023, "offset": 4097, "consecutive_failures": 0,
//	  "retry": {
//	    "9f2c…fingerprint": {"id": 2, "queue": [{"text": "...", "attempts": 1, "next": 1766000000}]}
//	  },
//	  "aggregate": {"watermark": 1766000000000, "rules": {...}}
//	}
//
// The retry keys are channel fingerprints, not names: a queue can only ever be
// resumed for the same numeric id pointing at the same target, so an import or
// a restore that changed a channel's configuration never inherits its backlog
// (spec: 只继承配置和目标均未变的渠道重试队列). A fingerprint that no longer
// matches any configured channel stays in the file as an orphan until
// DropOrphans removes it, so cleanup is a counted, confirmed decision.
//
// An existing file that is not a valid version-1 document is an error: the
// resident refuses to start and the file is left untouched — a pre-v0.3.0
// state, or one a newer version wrote, is never zeroed or replayed.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"standeside-alert/internal/aggregate"
	conf "standeside-alert/internal/config"
)

// stateVersion is the format this binary reads and writes. A file with no
// version, or with a later one, is refused with the file left as it is.
const stateVersion = 1

// rItem is one message waiting in a channel's queue: the text exactly as it is
// to be sent, how many times sending it failed, and the unix time of the next
// attempt (0 = due now). Seq numbers the item within this process run, so the
// worker that sent it pops exactly that item even if the queue was trimmed
// meanwhile; it is not persisted. Traces carries the traces following the item
// for outcome reporting; it too is not persisted.
type rItem struct {
	Text     string   `json:"text"`
	Attempts int      `json:"attempts"`
	Next     int64    `json:"next"`
	Seq      uint64   `json:"-"`
	Traces   []*Trace `json:"-"`
}

// chanQueue is one channel's in-memory queue. The items are the same list the
// state file persists; inflight is the seq of the item a worker is sending
// right now (0 = none), so at most one send per channel runs at a time and
// everything else keeps its order behind it.
type chanQueue struct {
	idNum      int    // the channel's numeric id, as the state file stores it
	id         string // its last known display name, for status and logs
	fp         string
	items      []rItem
	inflight   uint64
	sent       uint64
	failed     uint64
	lastSendAt time.Time
	lastOKAt   time.Time
	lastErr    string
	lastErrAt  time.Time
}

// head is the item a worker would act on next, or nil when the queue is empty.
func (q *chanQueue) head() *rItem {
	if len(q.items) == 0 {
		return nil
	}
	return &q.items[0]
}

// v1Queue is one fingerprint's queue as the state file stores it.
type v1Queue struct {
	ID    int     `json:"id"`
	Queue []rItem `json:"queue,omitempty"`
}

// v1State is the whole resident state as it is persisted.
type v1State struct {
	Version int `json:"version"`
	cursor
	ConsecutiveFailures int                 `json:"consecutive_failures"`
	Retry               map[string]*v1Queue `json:"retry,omitempty"`
	Aggregate           *aggregate.State    `json:"aggregate,omitempty"`
}

// loadResidentState reads the resident's state file. A missing file is a fresh
// start. Anything else that is not a valid version-1 document is an error
// naming the file: the caller refuses to start and the file is not touched.
func loadResidentState(path string) (*v1State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("%s: %v", path, err)
		}
		return &v1State{Version: stateVersion}, nil
	}
	var st v1State
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return nil, fmt.Errorf("%s: not a v0.3.0 resident state file (%v); move it away to start from an empty state", path, err)
	}
	if st.Version == 0 {
		return nil, fmt.Errorf("%s: not a versioned state file (pre-v0.3.0 formats are out of scope); move it away to start from an empty state", path)
	}
	if st.Version > stateVersion {
		return nil, fmt.Errorf("%s: state version %d is newer than this program (it reads version %d); move it away to start from an empty state", path, st.Version, stateVersion)
	}
	if st.Retry == nil {
		st.Retry = map[string]*v1Queue{}
	}
	// Seqs are per-run: renumber every loaded queue in file order, which is
	// send order.
	for _, q := range st.Retry {
		for i := range q.Queue {
			q.Queue[i].Seq = uint64(i + 1)
		}
	}
	return &st, nil
}

// channelFingerprint identifies a channel's delivery target: the numeric id,
// the type, and every configured parameter. A queue is keyed by it, so an
// edited webhook (or any other parameter) never inherits the old target's
// backlog, while a rename — which touches no target — does. Values that came
// from environment overrides are not part of it: they are not configuration
// the file carries, and rotating a credential through the environment should
// keep the backlog.
func channelFingerprint(c conf.Channel) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%s\x00", c.ID, c.Type)
	keys := make([]string, 0, len(c.Config))
	for k := range c.Config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "%s\x00%s\x00", k, c.Config[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// saveResidentState writes the resident's state atomically (tmp + fsync +
// rename). It runs under the resident lock, so it is the only writer.
func saveResidentState(path string, st *v1State) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
