package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"standeside-alert/internal/aggregate"
)

// aggFile is the aggregate rules file the page edits, or "" after writing a 404
// when neither ALERT_AGGREGATES nor ALERT_CONFIG_DIR says where it is.
func aggFile(w http.ResponseWriter) string {
	if cfg.aggFile == "" {
		http.Error(w, "404 page not found\n", http.StatusNotFound)
		return ""
	}
	return cfg.aggFile
}

// handleAggregatesGet returns the aggregate rules file as written. A file that
// does not exist is no rules, and is not created.
func handleAggregatesGet(w http.ResponseWriter, r *http.Request) {
	path := aggFile(w)
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			data = []byte("[]")
		} else {
			http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(data)
}

// handleAggregatesPut replaces the aggregate rules file with the list in the
// body. The bytes are checked the way the dispatcher checks them; a failure is
// a 400 and writes nothing.
func handleAggregatesPut(w http.ResponseWriter, r *http.Request) {
	path := aggFile(w)
	if path == "" {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	if err := aggregate.Check(body); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, bytes.TrimSpace(body), "", "  "); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	pretty.WriteByte('\n')
	if err := writeFileAtomic(path, pretty.Bytes()); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeFileAtomic writes data next to path and renames it over path.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".aggregates-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, 0o644)
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		os.Remove(tmp)
	}
	return werr
}

// replayMu guards the package variables rules and aggs while a test borrows
// them: the replay code reads them, and nothing else in --web does.
var replayMu sync.Mutex

// handleAggregatesTest runs the alerts in the body through the aggregate rules
// in the body (saved or not) and the rules on disk, and answers with exactly
// what --replay would print. It sends nothing and touches no state.
func handleAggregatesTest(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	var req struct {
		Rules  json.RawMessage `json:"rules"`
		Alerts string          `json:"alerts"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	loc, err := webLocation()
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	trial, err := aggregate.Parse(req.Rules, loc)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	rs, err := webRules(loc)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	replayMu.Lock()
	defer replayMu.Unlock()
	oldRules, oldAggs := rules, aggs
	rules, aggs = rs, trial
	defer func() { rules, aggs = oldRules, oldAggs }()
	var out, errw bytes.Buffer
	if replayLoaded(strings.NewReader(req.Alerts), 0, &out, &errw) != 0 {
		http.Error(w, errw.String(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(out.Bytes())
}
