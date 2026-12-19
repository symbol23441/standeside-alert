package main

// The resident's health as the unified entry renders it: 运行时间、最近检查、
// 待处理与重试数量、配置加载结果和各渠道实际投递状态 (spec 运行和管理). A
// channel with no delivery record shows zero times — the page shows that as
// 未知 rather than inventing a state, and no probe message is sent to find out.

import (
	"fmt"
	"sort"
	"time"
)

// ResidentStatus is the resident sender's whole health state. It is returned
// by Status as a *ResidentStatus and marshals to JSON for the status entry.
type ResidentStatus struct {
	Version        string    `json:"version"`
	StartedAt      time.Time `json:"started_at"`
	Now            time.Time `json:"now"`
	ScanEveryMS    int64     `json:"scan_interval_ms"`
	ConfigDir      string    `json:"config_dir"`
	ConfigDigest   string    `json:"config_digest,omitempty"`
	ConfigLoadedAt time.Time `json:"config_loaded_at"`
	// ConfigError is the reload problem the last round hit, and the set in use
	// is the one loaded at ConfigLoadedAt — 继续使用上一份有效配置.
	ConfigError string `json:"config_error,omitempty"`

	AlertsFile string `json:"alerts_file"`
	StateFile  string `json:"state_file"`
	Cursor     cursor `json:"cursor"`

	ConsecutiveFailures int `json:"consecutive_failures"`
	// Pending is every message waiting in a queue, Retrying those that have
	// already failed at least once.
	Pending  int `json:"pending"`
	Retrying int `json:"retrying"`

	LastScan         time.Time `json:"last_scan"`
	LastPersist      time.Time `json:"last_persist"`
	LastPersistError string    `json:"last_persist_error,omitempty"`

	// Aggregation is "off" or "on, N rule(s)".
	Aggregation string                  `json:"aggregation"`
	Channels    []ResidentChannelStatus `json:"channels"`
	Orphans     []ResidentOrphanStatus  `json:"orphans,omitempty"`
}

// ResidentChannelStatus is one configured channel instance's delivery state.
type ResidentChannelStatus struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Enabled bool   `json:"enabled"`
	// Error is the instance's own build failure, if any: the channel takes no
	// part in delivery until its configuration is fixed.
	Error string `json:"error,omitempty"`

	Queued   int  `json:"queued"`
	Retrying int  `json:"retrying"`
	Sending  bool `json:"sending,omitempty"`

	Sent   uint64 `json:"sent"`
	Failed uint64 `json:"failed"`

	LastSendAt  time.Time `json:"last_send_at"`
	LastOKAt    time.Time `json:"last_ok_at"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at"`
}

// ResidentOrphanStatus is a backlog whose fingerprint no longer matches any
// configured channel: left behind by an import, a restore or an edit, and
// cleaned up by DropOrphans once the operator confirms.
type ResidentOrphanStatus struct {
	Fingerprint string `json:"fingerprint"`
	ID          int    `json:"id"`
	Name        string `json:"name,omitempty"`
	Lines       int    `json:"lines"`
	Reason      string `json:"reason"`
}

// Status builds a snapshot of the resident's health. It never blocks a round
// for long and is safe to call at any time, from any goroutine.
func (r *Resident) Status() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &ResidentStatus{
		Version:             r.version,
		StartedAt:           r.startedAt,
		Now:                 r.nowFn(),
		ScanEveryMS:         r.scanEvery.Milliseconds(),
		ConfigDir:           r.store.Dir(),
		ConfigDigest:        r.digest,
		ConfigLoadedAt:      r.configLoadedAt,
		ConfigError:         r.configErr,
		AlertsFile:          r.alertsFile,
		StateFile:           r.stateFile,
		Cursor:              r.cursor,
		ConsecutiveFailures: r.consec,
		LastScan:            r.lastScan,
		LastPersist:         r.lastPersist,
		LastPersistError:    r.lastPersistErr,
	}
	if r.aggs.Len() > 0 {
		s.Aggregation = fmt.Sprintf("on, %d rule(s)", r.aggs.Len())
	} else {
		s.Aggregation = "off"
	}

	configured := map[string]bool{}
	for _, inst := range r.order {
		configured[inst.fp] = true
		cs := ResidentChannelStatus{
			ID:      inst.cfg.ID,
			Name:    inst.cfg.Name,
			Type:    inst.cfg.Type,
			Enabled: inst.cfg.IsEnabled(),
			Error:   inst.err,
		}
		if q := r.queues[inst.fp]; q != nil {
			cs.Queued = len(q.items)
			for i := range q.items {
				if q.items[i].Attempts > 0 {
					cs.Retrying++
				}
			}
			cs.Sending = q.inflight != 0
			cs.Sent, cs.Failed = q.sent, q.failed
			cs.LastSendAt, cs.LastOKAt = q.lastSendAt, q.lastOKAt
			cs.LastError, cs.LastErrorAt = q.lastErr, q.lastErrAt
		}
		s.Pending += cs.Queued
		s.Retrying += cs.Retrying
		s.Channels = append(s.Channels, cs)
	}

	for fp, q := range r.queues {
		if configured[fp] {
			continue
		}
		reason := "channel removed from the configuration"
		for _, inst := range r.order {
			if inst.cfg.ID == q.idNum {
				reason = "channel target changed"
				break
			}
		}
		s.Orphans = append(s.Orphans, ResidentOrphanStatus{
			Fingerprint: fp, ID: q.idNum, Name: q.id, Lines: len(q.items), Reason: reason,
		})
		s.Pending += len(q.items)
	}
	sort.Slice(s.Orphans, func(i, j int) bool { return s.Orphans[i].Fingerprint < s.Orphans[j].Fingerprint })
	return s
}
