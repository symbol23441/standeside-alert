package main

import (
	"encoding/json"
	"fmt"
	"os"
)

// state is the cursor: which file (inode) and how far into it has been sent.
type state struct {
	Inode               uint64 `json:"inode"`
	Offset              int64  `json:"offset"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
}

func loadState() state {
	var st state
	data, err := os.ReadFile(cfg.stateFile)
	if err != nil || json.Unmarshal(data, &st) != nil {
		return state{}
	}
	return st
}

// saveState writes the cursor atomically (tmp + fsync + rename).
// Same layout as the former Python dispatcher, so upgrading keeps the cursor.
func saveState(st state) error {
	tmp := cfg.stateFile + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, `{"inode": %d, "offset": %d, "consecutive_failures": %d}`,
		st.Inode, st.Offset, st.ConsecutiveFailures)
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
