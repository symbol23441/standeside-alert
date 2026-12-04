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
	Inode               uint64                 `json:"inode"`
	Offset              int64                  `json:"offset"`
	ConsecutiveFailures int                    `json:"consecutive_failures"`
	Retry               map[string][]retryItem `json:"retry,omitempty"`
	Aggregate           *aggregate.State       `json:"aggregate,omitempty"`
}

func loadState() state {
	var st state
	data, err := os.ReadFile(cfg.stateFile)
	if err != nil || json.Unmarshal(data, &st) != nil {
		st = state{}
	}
	if st.Retry == nil {
		st.Retry = map[string][]retryItem{}
	}
	return st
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
