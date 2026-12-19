package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"time"
)

// Defaults for the settings the code decides, matching what the dispatcher
// used to read from the environment alone.
const (
	defaultAlertsFile  = "/var/log/alerts/alerts.ndjson"
	defaultWebListen   = "127.0.0.1:8099"
	defaultWebOn       = true
	defaultBatchMax    = 500
	defaultMinInterval = 0
	defaultFailAlert   = 10
	defaultMaxMsgBytes = 4000
	defaultRetryMax    = 10
	defaultBackoffSec  = 60
	defaultBackoffMax  = 3600
	defaultQueueMax    = 500
	defaultRotateBytes = int64(64 * 1024 * 1024)
	defaultRetainDays  = 30
	stateFileName      = ".alert-dispatch.state"
	sentLogName        = "alerts-sent.log"
)

// Settings is settings.json, the run parameters. Every field is optional: a
// field left out keeps the program default, and an ALERT_* environment
// variable overrides both at run time. Overrides are applied by Resolved and
// never written back, so the file keeps only what was saved into it.
//
// The fields are pointers to tell "unset" from a set zero, which matters
// where zero means something: retry_max 0 retries forever, min_interval_ms 0
// paces nothing, rotate false turns rotation off. An empty string value is
// the same as an unset one, the way the environment is read everywhere else.
type Settings struct {
	AlertsFile         *string `json:"alerts_file,omitempty"`           // ALERTS_FILE
	StateFile          *string `json:"state_file,omitempty"`            // ALERT_STATE_FILE
	SentLog            *string `json:"sent_log,omitempty"`              // ALERT_SENT_LOG
	WebListen          *string `json:"web_listen,omitempty"`            // ALERT_WEB_LISTEN
	WebToken           *string `json:"web_token,omitempty"`             // ALERT_WEB_TOKEN
	Web                *bool   `json:"web,omitempty"`                   // ALERT_WEB; serve starts the web unless it is off
	TZ                 *string `json:"tz,omitempty"`                    // ALERT_TZ
	BatchMax           *int    `json:"batch_max,omitempty"`             // ALERT_BATCH_MAX
	MinIntervalMs      *int    `json:"min_interval_ms,omitempty"`       // ALERT_MIN_INTERVAL_MS
	FailAlertAfter     *int    `json:"fail_alert_after,omitempty"`      // ALERT_FAIL_ALERT_AFTER
	MaxMsgBytes        *int    `json:"max_msg_bytes,omitempty"`         // ALERT_MAX_MSG_BYTES
	RetryMax           *int    `json:"retry_max,omitempty"`             // ALERT_RETRY_MAX; 0 retries forever
	RetryBackoffSec    *int    `json:"retry_backoff_sec,omitempty"`     // ALERT_RETRY_BACKOFF_SEC
	RetryBackoffMaxSec *int    `json:"retry_backoff_max_sec,omitempty"` // ALERT_RETRY_BACKOFF_MAX_SEC
	RetryQueueMax      *int    `json:"retry_queue_max,omitempty"`       // ALERT_RETRY_QUEUE_MAX
	Rotate             *bool   `json:"rotate,omitempty"`                // ALERT_ROTATE
	RotateMaxBytes     *int64  `json:"rotate_max_bytes,omitempty"`      // ALERT_ROTATE_MAX_BYTES
	RetainDays         *int    `json:"retain_days,omitempty"`           // ALERT_RETAIN_DAYS
	Compress           *bool   `json:"compress,omitempty"`              // ALERT_COMPRESS
}

// Resolved is Settings with every field filled in: the default for a field
// that is unset, then the ALERT_* environment override on top. getenv is
// normally os.Getenv. An environment value that is not a number for a number
// field is ignored, the way the dispatcher ignores one; for the two on/off
// fields, only the value "0" turns them off, as ALERT_ROTATE always did.
type Resolved struct {
	AlertsFile         string
	StateFile          string
	SentLog            string
	WebListen          string
	WebToken           string
	Web                bool
	TZ                 string
	BatchMax           int
	MinIntervalMs      int
	FailAlertAfter     int
	MaxMsgBytes        int
	RetryMax           int
	RetryBackoffSec    int
	RetryBackoffMaxSec int
	RetryQueueMax      int
	Rotate             bool
	RotateMaxBytes     int64
	RetainDays         int
	Compress           bool
}

func (s Settings) Resolved(getenv func(string) string) Resolved {
	var r Resolved
	r.AlertsFile = s.str(getenv, "ALERTS_FILE", s.AlertsFile, defaultAlertsFile)
	// The state and sent-log defaults sit next to the alerts file, which an
	// override of alerts_file moves.
	r.StateFile = s.str(getenv, "ALERT_STATE_FILE", s.StateFile, filepath.Join(filepath.Dir(r.AlertsFile), stateFileName))
	r.SentLog = s.str(getenv, "ALERT_SENT_LOG", s.SentLog, filepath.Join(filepath.Dir(r.AlertsFile), sentLogName))
	r.WebListen = s.str(getenv, "ALERT_WEB_LISTEN", s.WebListen, defaultWebListen)
	r.WebToken = s.str(getenv, "ALERT_WEB_TOKEN", s.WebToken, "")
	r.Web = s.onOff(getenv, "ALERT_WEB", s.Web, defaultWebOn)
	r.TZ = s.str(getenv, "ALERT_TZ", s.TZ, "")
	r.BatchMax = s.num(getenv, "ALERT_BATCH_MAX", s.BatchMax, defaultBatchMax)
	r.MinIntervalMs = s.num(getenv, "ALERT_MIN_INTERVAL_MS", s.MinIntervalMs, defaultMinInterval)
	r.FailAlertAfter = s.num(getenv, "ALERT_FAIL_ALERT_AFTER", s.FailAlertAfter, defaultFailAlert)
	r.MaxMsgBytes = s.num(getenv, "ALERT_MAX_MSG_BYTES", s.MaxMsgBytes, defaultMaxMsgBytes)
	r.RetryMax = s.num(getenv, "ALERT_RETRY_MAX", s.RetryMax, defaultRetryMax)
	r.RetryBackoffSec = s.num(getenv, "ALERT_RETRY_BACKOFF_SEC", s.RetryBackoffSec, defaultBackoffSec)
	r.RetryBackoffMaxSec = s.num(getenv, "ALERT_RETRY_BACKOFF_MAX_SEC", s.RetryBackoffMaxSec, defaultBackoffMax)
	r.RetryQueueMax = s.num(getenv, "ALERT_RETRY_QUEUE_MAX", s.RetryQueueMax, defaultQueueMax)
	r.Rotate = s.onOff(getenv, "ALERT_ROTATE", s.Rotate, true)
	r.RotateMaxBytes = s.num64(getenv, "ALERT_ROTATE_MAX_BYTES", s.RotateMaxBytes, defaultRotateBytes)
	r.RetainDays = s.num(getenv, "ALERT_RETAIN_DAYS", s.RetainDays, defaultRetainDays)
	r.Compress = s.onOff(getenv, "ALERT_COMPRESS", s.Compress, true)
	return r
}

func (Settings) str(getenv func(string) string, key string, set *string, def string) string {
	if v := getenv(key); v != "" {
		return v
	}
	if set != nil && *set != "" {
		return *set
	}
	return def
}

func (Settings) num(getenv func(string) string, key string, set *int, def int) int {
	if v := getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		return def
	}
	if set != nil {
		return *set
	}
	return def
}

func (Settings) num64(getenv func(string) string, key string, set *int64, def int64) int64 {
	if v := getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
		return def
	}
	if set != nil {
		return *set
	}
	return def
}

func (Settings) onOff(getenv func(string) string, key string, set *bool, def bool) bool {
	if v := getenv(key); v != "" {
		return v != "0"
	}
	if set != nil {
		return *set
	}
	return def
}

// checkSettings rejects the settings that are wrong on their face: a
// negative count, a timezone name the standard library does not know. The
// location it returns is the zone ALERT_TZ (or tz) names, or nil for none.
func checkSettings(s Settings) (*time.Location, error) {
	for _, c := range []struct {
		name string
		n    any
	}{
		{"batch_max", s.BatchMax}, {"min_interval_ms", s.MinIntervalMs},
		{"fail_alert_after", s.FailAlertAfter}, {"max_msg_bytes", s.MaxMsgBytes},
		{"retry_max", s.RetryMax}, {"retry_backoff_sec", s.RetryBackoffSec},
		{"retry_backoff_max_sec", s.RetryBackoffMaxSec}, {"retry_queue_max", s.RetryQueueMax},
		{"rotate_max_bytes", s.RotateMaxBytes}, {"retain_days", s.RetainDays},
	} {
		switch n := c.n.(type) {
		case *int:
			if n != nil && *n < 0 {
				return nil, fmt.Errorf("%s must not be negative", c.name)
			}
		case *int64:
			if n != nil && *n < 0 {
				return nil, fmt.Errorf("%s must not be negative", c.name)
			}
		}
	}
	if s.TZ == nil || *s.TZ == "" {
		return nil, nil
	}
	loc, err := time.LoadLocation(*s.TZ)
	if err != nil {
		return nil, fmt.Errorf("tz: %v", err)
	}
	return loc, nil
}

// decodeSettings parses settings.json strictly: an unknown field is an error,
// so a misspelled name is reported instead of silently ignored.
func decodeSettings(data []byte) (Settings, error) {
	var s Settings
	if len(bytes.TrimSpace(data)) == 0 {
		return s, fmt.Errorf("file is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	return s, nil
}
