package main

import (
	"encoding/json"
	"fmt"
	"os"

	"standeside-alert/internal/aggregate"
)

// state is the cursor (which file, inode, and how far into it every channel has been
// offered the lines) plus each channel's queue of lines to retry.
type state struct {
	cursor
	ConsecutiveFailures int                    `json:"consecutive_failures"`
	Retry               map[string][]retryItem `json:"retry,omitempty"`
	Aggregate           *aggregate.State       `json:"aggregate,omitempty"`
}

// loadState reads the state file. A file that exists but cannot be parsed, or
// that carries a version field — the resident sender's v0.3.0 format, which
// this one-shot mode must not reinterpret — is an error: the caller reports it
// and the file is left exactly as it is, rather than silently starting over.
func loadState() (state, error) {
	var st state
	data, err := os.ReadFile(cfg.stateFile)
	if err != nil {
		if !os.IsNotExist(err) {
			return st, err
		}
		st.Retry = map[string][]retryItem{}
		return st, nil
	}
	var probe map[string]json.RawMessage
	unreadable := fmt.Errorf("%s: not a state file this mode can read; move it away to start from an empty cursor", cfg.stateFile)
	if json.Unmarshal(data, &probe) != nil {
		return st, unreadable
	}
	if _, versioned := probe["version"]; versioned {
		return st, fmt.Errorf("%s: versioned (v0.3.0) state belongs to the resident sender; move it away to start from an empty cursor", cfg.stateFile)
	}
	if json.Unmarshal(data, &st) != nil {
		return st, unreadable
	}
	if st.Retry == nil {
		st.Retry = map[string][]retryItem{}
	}
	return st, nil
}

// saveState writes the cursor atomically (tmp + fsync + rename).
// The first three fields keep the former Python dispatcher's layout, so upgrading keeps the cursor.
func saveState(st state) error {
	retry := ""
	if len(st.Retry) > 0 {
		data, err := json.Marshal(st.Retry)
		if err != nil {
			return err
		}
		retry = `, "retry": ` + string(data)
	}
	agg := ""
	if st.Aggregate != nil {
		data, err := json.Marshal(st.Aggregate)
		if err != nil {
			return err
		}
		agg = `, "aggregate": ` + string(data)
	}
	tmp := cfg.stateFile + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, `{"inode": %d, "offset": %d, "consecutive_failures": %d%s%s}`,
		st.Inode, st.Offset, st.ConsecutiveFailures, retry, agg)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, cfg.stateFile)
}
