// alert-dispatch forwards new lines of ALERTS_FILE to a channel, one line per message.
//
// Stateless apart from a cursor file {inode, offset, consecutive_failures}.
// Run as a oneshot from a systemd timer (or cron) with flock protecting re-entry.
// Exit code: 0 if every pending line was sent (or nothing pending), 1 on send failure.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"standeside-alert/internal/channel"
)

// version is set at build time: -ldflags "-X main.version=..."
var version = "dev"

type config struct {
	alertsFile     string
	stateFile      string
	sentLog        string
	channel        string
	batchMax       int
	minInterval    time.Duration
	failAlertAfter int
	maxMsgBytes    int
	// Built-in rotation (no logrotate needed). rotate=false disables it entirely.
	rotate         bool
	rotateMaxBytes int64
	retainDays     int
	compress       bool
}

var cfg config

func loadConfig() {
	cfg.alertsFile = envStr("ALERTS_FILE", "/var/log/alerts/alerts.ndjson")
	dir := filepath.Dir(cfg.alertsFile)
	cfg.stateFile = envStr("ALERT_STATE_FILE", filepath.Join(dir, ".alert-dispatch.state"))
	cfg.sentLog = envStr("ALERT_SENT_LOG", filepath.Join(dir, "alerts-sent.log"))
	cfg.channel = strings.ToLower(envStr("ALERT_CHANNEL", "file"))
	cfg.batchMax = envInt("ALERT_BATCH_MAX", 500)
	cfg.minInterval = time.Duration(envInt("ALERT_MIN_INTERVAL_MS", 0)) * time.Millisecond
	cfg.failAlertAfter = envInt("ALERT_FAIL_ALERT_AFTER", 10)
	cfg.maxMsgBytes = envInt("ALERT_MAX_MSG_BYTES", 4000)
	cfg.rotate = os.Getenv("ALERT_ROTATE") != "0"
	cfg.rotateMaxBytes = int64(envInt("ALERT_ROTATE_MAX_BYTES", 64*1024*1024))
	cfg.retainDays = envInt("ALERT_RETAIN_DAYS", 30)
	cfg.compress = os.Getenv("ALERT_COMPRESS") != "0"
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		logf("ignoring %s=%q (not an integer), using %d", key, v, def)
		return def
	}
	return n
}

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "alert-dispatch: "+format+"\n", a...)
}

// ---------------------------------------------------------------- channel

var ch channel.Channel

// send delivers exactly line as one message via the configured channel.
func send(line string) error {
	if ch == nil {
		env := channel.FromEnviron()
		// Channels see the same resolved paths as the dispatcher, even when they came from defaults.
		env["ALERTS_FILE"], env["ALERT_SENT_LOG"] = cfg.alertsFile, cfg.sentLog
		c, err := channel.Get(env)
		if err != nil {
			return err
		}
		ch = c
	}
	return ch.Send(truncate(line))
}

func truncate(text string) string {
	if len(text) <= cfg.maxMsgBytes {
		return text
	}
	n := max(cfg.maxMsgBytes-40, 0)
	// Cutting mid-rune leaves an invalid tail; drop it.
	cut := strings.ToValidUTF8(text[:n], "")
	return fmt.Sprintf("%s...[truncated %d bytes]", cut, len(text))
}

// mark prefixes lines that are not a JSON object so the receiver can tell.
func mark(line string) string {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "{") && json.Valid([]byte(t)) {
		return line
	}
	return "[unparsable] " + line
}

// ---------------------------------------------------------------- main

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println("alert-dispatch", version)
		return
	}
	channel.Version = version
	loadConfig()
	os.Exit(run())
}

func run() int {
	ensureAlertsFile(cfg.alertsFile)
	st := loadState()
	pending := readPending(cfg.alertsFile, &st)
	if len(pending) == 0 {
		if !saveStateLogged(st) {
			return 1
		}
		housekeeping(&st)
		return 0
	}

	sent := 0
	var lastSend time.Time
	for _, p := range pending[:min(len(pending), max(cfg.batchMax, 0))] {
		msg := mark(p.text)
		if cfg.minInterval > 0 && !lastSend.IsZero() {
			if wait := cfg.minInterval - time.Since(lastSend); wait > 0 {
				time.Sleep(wait)
			}
		}
		if err := send(msg); err != nil {
			st.ConsecutiveFailures++
			logf("send failed after %d line(s): %v (consecutive failures: %d)", sent, err, st.ConsecutiveFailures)
			if st.ConsecutiveFailures == cfg.failAlertAfter {
				selfAlert(st.ConsecutiveFailures, err.Error())
			}
			saveStateLogged(st)
			return 1
		}
		lastSend = time.Now()
		st.Inode, st.Offset = p.inode, p.end
		sent++
	}

	st.ConsecutiveFailures = 0
	if !saveStateLogged(st) {
		return 1 // lines were sent but the cursor did not move: they will be sent again
	}
	housekeeping(&st)
	if remaining := len(pending) - sent; remaining > 0 {
		logf("sent %d line(s), %d left for next run", sent, remaining)
	} else {
		logf("sent %d line(s)", sent)
	}
	return 0
}

func saveStateLogged(st state) bool {
	if err := saveState(st); err != nil {
		logf("cannot save state %s: %v", cfg.stateFile, err)
		return false
	}
	return true
}

// selfAlert appends a dispatch_failing record to the alert file itself.
func selfAlert(n int, errText string) {
	rec := fmt.Sprintf(`{"ts": %s, "src": "alert-dispatch", "kind": "dispatch_failing", "consecutive_failures": %d, "channel": %s, "error": %s}`,
		jsonString(time.Now().UTC().Format("2006-01-02T15:04:05Z")), n,
		jsonString(cfg.channel), jsonString(clipRunes(errText, 300)))
	f, err := os.OpenFile(cfg.alertsFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err == nil {
		_, err = f.WriteString(rec + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		logf("could not write self-alert: %v", err)
	}
}

// jsonString encodes s as a JSON string without escaping <, > and &.
func jsonString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ---------------------------------------------------------------- alerts file

const alertsFileMode = 0o666 // any local user may append

// ensureAlertsFile makes sure path exists with mode 0666 so every local user can append.
//
// Writers only ever append to an existing file; the dispatcher is the one that
// creates it (at startup and right after rotation). If a writer did create it
// first, its umask would apply, so we also repair the mode.
func ensureAlertsFile(path string) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, alertsFileMode)
	if os.IsExist(err) {
		fi, err := os.Stat(path)
		if err == nil && fi.Mode().Perm() != alertsFileMode {
			err = os.Chmod(path, alertsFileMode)
		}
		if err != nil {
			logf("cannot set mode on %s: %v", path, err)
		}
		return
	}
	if err != nil {
		logf("cannot create %s: %v", path, err)
		return
	}
	defer f.Close()
	if err := f.Chmod(alertsFileMode); err != nil { // undo umask
		logf("cannot set mode on %s: %v", path, err)
	}
}
