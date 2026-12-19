// alert-dispatch forwards new lines of ALERTS_FILE to a channel, one line per message.
//
// Stateless apart from a cursor file {inode, offset, consecutive_failures}.
// Run as a oneshot from a systemd timer (or cron) with flock protecting re-entry.
// Exit code: 0 if every pending line was sent (or nothing pending), 1 on send failure.
//
// alert-dispatch --test [text] sends one test message through ALERT_CHANNEL and exits.
// alert-dispatch --preview [alert JSON] prints one alert's post-processing and sends nothing.
// alert-dispatch --replay [--replay-for duration] [file] simulates aggregation over NDJSON and sends nothing.
// alert-dispatch --web [addr] serves the configuration page. The address is the
// flag, else ALERT_WEB_LISTEN, else 127.0.0.1:8099. A loopback listen checks Host
// and needs no token; any other listen requires ALERT_WEB_TOKEN.
//
// This same main package is the unified alert entry of v0.3.0: under the
// published program name alert, entry.go dispatches the whole surface
// (serve, web, install/start/stop/restart/status/uninstall, and the write
// commands of internal/cli). Under the name alert-dispatch everything above
// behaves exactly as it always did.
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

	"standeside-alert/internal/aggregate"
	"standeside-alert/internal/channel"
	"standeside-alert/internal/cli"
	"standeside-alert/internal/envfile"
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
	// Per-channel retry (see deliver.go). retryMax=0 retries forever.
	retryMax    int
	backoffBase time.Duration
	backoffMax  time.Duration
	queueMax    int
	// Built-in rotation (no logrotate needed). rotate=false disables it entirely.
	rotate         bool
	rotateMaxBytes int64
	retainDays     int
	compress       bool
	// Post-processing for channels read by people (see internal/postproc); "" = none.
	rulesFile string
	// Aggregation before the rules (see internal/aggregate); "" = none.
	aggFile string
	// location is the zone ALERT_TZ names, or nil when it is unset. ts is shown in
	// it; matching and the raw alert line are not.
	location *time.Location
}

var cfg config

func loadConfig() {
	cfg.alertsFile = envStr("ALERTS_FILE", "/var/log/alerts/alerts.ndjson")
	dir := filepath.Dir(cfg.alertsFile)
	cfg.stateFile = envStr("ALERT_STATE_FILE", filepath.Join(dir, ".alert-dispatch.state"))
	cfg.sentLog = envStr("ALERT_SENT_LOG", filepath.Join(dir, "alerts-sent.log"))
	cfg.channel = strings.ToLower(os.Getenv("ALERT_CHANNEL"))
	cfg.batchMax = envInt("ALERT_BATCH_MAX", 500)
	cfg.minInterval = time.Duration(envInt("ALERT_MIN_INTERVAL_MS", 0)) * time.Millisecond
	cfg.failAlertAfter = envInt("ALERT_FAIL_ALERT_AFTER", 10)
	cfg.maxMsgBytes = envInt("ALERT_MAX_MSG_BYTES", 4000)
	cfg.retryMax = envInt("ALERT_RETRY_MAX", 10)
	cfg.backoffBase = time.Duration(envInt("ALERT_RETRY_BACKOFF_SEC", 60)) * time.Second
	cfg.backoffMax = time.Duration(envInt("ALERT_RETRY_BACKOFF_MAX_SEC", 3600)) * time.Second
	cfg.queueMax = envInt("ALERT_RETRY_QUEUE_MAX", 500)
	cfg.rotate = os.Getenv("ALERT_ROTATE") != "0"
	cfg.rotateMaxBytes = int64(envInt("ALERT_ROTATE_MAX_BYTES", 64*1024*1024))
	cfg.retainDays = envInt("ALERT_RETAIN_DAYS", 30)
	cfg.compress = os.Getenv("ALERT_COMPRESS") != "0"
	cfg.rulesFile = os.Getenv("ALERT_RULES")
	cfg.aggFile = os.Getenv("ALERT_AGGREGATES")
}

// webEnvKeys are the variables --web reads from ALERT_ENV_FILE. The dispatcher's
// own run, --preview and --test never read that file.
var webEnvKeys = []string{
	"ALERT_RULES",
	"ALERT_AGGREGATES",
	"ALERT_TZ",
	"ALERT_MAX_MSG_BYTES",
	"ALERT_WEB_LISTEN",
	"ALERT_WEB_TOKEN",
}

// Names of the files in ALERT_CONFIG_DIR.
const (
	configEnvName  = "alert-dispatch.env"
	configRules    = "rules.json"
	configAggs     = "aggregates.json"
	configDirKey   = "ALERT_CONFIG_DIR"
	configEnvKey   = "ALERT_ENV_FILE"
	configRulesKey = "ALERT_RULES"
	configAggsKey  = "ALERT_AGGREGATES"
)

// applyConfigDir fills in the paths ALERT_CONFIG_DIR implies: the directory
// holds the env file, rules.json (with templates/ next to it) and
// aggregates.json, so a deployment's whole configuration is one directory that
// names no absolute path. A variable that is already set wins, and a file that
// is not there leaves its variable unset: no rules, no aggregation. keys says
// which variables to fill, because --web must read the env file before the
// rest is decided. --web passes missingToo for the rules and aggregates: it
// creates those files on the first save, so it needs their paths either way.
func applyConfigDir(missingToo bool, keys ...string) {
	dir := os.Getenv(configDirKey)
	if dir == "" {
		return
	}
	names := map[string]string{configEnvKey: configEnvName, configRulesKey: configRules, configAggsKey: configAggs}
	for _, key := range keys {
		if os.Getenv(key) != "" {
			continue
		}
		path := filepath.Join(dir, names[key])
		if _, err := os.Stat(path); err == nil || missingToo {
			os.Setenv(key, path)
		}
	}
}

// applyWebEnvFile copies those variables out of the systemd EnvironmentFile named
// by ALERT_ENV_FILE. A non-empty value already in the process environment wins.
// An empty value counts as unset, the same way envStr treats it, so the file can
// still fill it. ALERT_ENV_FILE unset does nothing. A file that cannot be read,
// or a line that cannot be parsed, is an error.
func applyWebEnvFile() error {
	path := os.Getenv("ALERT_ENV_FILE")
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("ALERT_ENV_FILE: %v", err)
	}
	defer f.Close()
	vals, err := envfile.Parse(f)
	if err != nil {
		return fmt.Errorf("ALERT_ENV_FILE: %v", err)
	}
	for _, key := range webEnvKeys {
		// A value already in the process environment wins, including over a later
		// duplicate in the file. An empty value is "not set", the same way envStr
		// treats it, so the file can still fill it.
		if os.Getenv(key) != "" {
			continue
		}
		if v, ok := vals[key]; ok {
			if err := os.Setenv(key, v); err != nil {
				return fmt.Errorf("ALERT_ENV_FILE: %s: %v", key, err)
			}
		}
	}
	return nil
}

// webListen is the address --web binds. flag is the argument after --web; empty
// means it was not given, so ALERT_WEB_LISTEN is used, then the default.
func webListen(flag string) string {
	if flag != "" {
		return flag
	}
	if v := os.Getenv("ALERT_WEB_LISTEN"); v != "" {
		return v
	}
	return defaultListen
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

func truncate(text string) string {
	return clipTo(text, cfg.maxMsgBytes)
}

// clipTo shortens text to at most n bytes, the way truncate does.
func clipTo(text string, n int) string {
	if len(text) <= n {
		return text
	}
	n = max(n-40, 0)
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

// main dispatches on the program name. Built (or renamed) alert-dispatch the
// binary keeps the pre-unification behaviour of legacyMain exactly — a bare
// run is one dispatch round, --test/--preview/--replay/--web are the internal
// helpers — so timers, scripts and the old tests keep working. Under any
// other name, the published one being alert, the unified entry of entry.go
// runs.
func main() {
	channel.Version = version
	os.Exit(entryMain(os.Args, cli.Streams{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}))
}

// legacyMain is the dispatch of the dispatcher binary as it was before the
// unified entry, unchanged. It still exits the process directly, the way it
// always did.
func legacyMain(argv []string) int {
	args := argv[1:]
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-version") {
		fmt.Println("alert-dispatch", version)
		return 0
	}
	channel.Version = version
	// --web reads its env file first, so it fills these in further down.
	if len(args) == 0 || args[0] != "--web" {
		applyConfigDir(false, configRulesKey, configAggsKey)
	}
	loadConfig()
	if len(args) > 0 && args[0] == "--test" {
		os.Exit(sendTest(strings.Join(args[1:], " ")))
	}
	if len(args) > 0 && args[0] == "--preview" {
		os.Exit(preview(strings.Join(args[1:], " "), os.Stdin, os.Stdout, os.Stderr))
	}
	if len(args) > 0 && args[0] == "--replay" {
		os.Exit(replayMain(args[1:]))
	}
	if len(args) > 0 && args[0] == "--web" {
		applyConfigDir(false, configEnvKey)
		if err := applyWebEnvFile(); err != nil {
			logf("%v", err)
			os.Exit(1)
		}
		applyConfigDir(true, configRulesKey, configAggsKey)
		// The file may have supplied the variables loadConfig already read.
		loadConfig()
		addr := ""
		if len(args) > 1 {
			addr = args[1]
		}
		os.Exit(serveWeb(webListen(addr)))
	}
	return run()
}

// testLine is the one line --test sends. msg empty is the stock text.
func testLine(msg string) string {
	if msg == "" {
		msg = "test message, please ignore"
	}
	host, _ := os.Hostname()
	return fmt.Sprintf(`{"ts": %s, "src": "alert-dispatch", "kind": "test", "host": %s, "msg": %s}`,
		jsonString(time.Now().UTC().Format("2006-01-02T15:04:05Z")), jsonString(host), jsonString(msg))
}

// sendTest sends one test message to every configured channel, bypassing the alerts
// file, the cursor and the retry queues, so a new channel config can be checked by hand.
func sendTest(msg string) int {
	os.Setenv("ALERT_TEST_SEND", "1") // phone-call channels call regardless of their filter and interval
	if err := loadChannels(); err != nil {
		logf("%v", err)
		return 1
	}
	if len(chans) == 0 {
		logf("ALERT_CHANNEL is empty: no channel to send a test message to")
		return 1
	}
	line := testLine(msg)
	code := 0
	for _, c := range chans {
		if attempt(c, line) != nil {
			code = 1 // attempt has logged why
			continue
		}
		logf("%s: test message sent", c.Name())
	}
	return code
}

// sendTestEnv sends the same line to the one channel named by env["ALERT_CHANNEL"].
// env is the environment that channel is built from; nothing is read from or
// written to the process environment, and the alerts file, cursor and retry
// queues are not touched. The text is the channel's own error.
func sendTestEnv(env channel.Env) error {
	env["ALERT_TEST_SEND"] = "1"
	list, err := channel.Get(env)
	if err != nil {
		return err
	}
	if len(list) != 1 {
		return fmt.Errorf("test send needs exactly one channel")
	}
	return list[0].Send(testLine(""))
}

func run() int {
	ensureAlertsFile(cfg.alertsFile)
	// A bad channel config, or an ALERT_TZ time.LoadLocation rejects, fails before
	// the cursor is read, so the state file is not touched at all. ALERT_TZ is
	// checked even when ALERT_RULES is unset.
	if err := loadChannels(); err != nil {
		logf("%v", err)
		return 1
	}
	if err := loadTimezone(); err != nil {
		logf("%v", err)
		return 1
	}
	if err := loadRules(); err != nil {
		logf("%v", err) // a config error: leave the cursor where it is
		return 1
	}
	if err := loadAggregates(); err != nil {
		logf("%v", err) // a config error: the state has not been read, so the cursor stays
		return 1
	}
	if err := checkRuleTargets(); err != nil {
		logf("%v", err)
		return 1
	}
	st, err := loadState()
	if err != nil {
		logf("%v", err) // an unreadable state file: leave it exactly as it is
		return 1
	}
	if !aggregating() {
		st.Aggregate = nil // aggregation is off: drop whatever an earlier run saved
	} else {
		if st.Aggregate == nil {
			st.Aggregate = &aggregate.State{}
		}
		logNotes(aggs.Prepare(st.Aggregate))
	}
	retryQueues(&st)

	pending := readPending(cfg.alertsFile, &st.cursor)
	sent := 0
	for _, p := range pending[:min(len(pending), max(cfg.batchMax, 0))] {
		if !aggregating() || isSelfAlert(p.text) || mark(p.text) != p.text {
			deliver(&st, mark(p.text))
		} else if out, failed := offerLine(&st, p.text); failed {
			deliver(&st, mark(p.text))
		} else {
			logNotes(out.Notes)
			if !out.Drop {
				deliver(&st, p.text)
			}
			deliverDerived(&st, out.Derived)
		}
		st.Inode, st.Offset = p.inode, p.end
		sent++
	}
	if aggregating() {
		caughtUp := sent == len(pending)
		if out, failed := tickAggregates(&st, caughtUp); !failed {
			logNotes(out.Notes)
			deliverDerived(&st, out.Derived)
		}
	}

	waiting := queued(&st)
	if tally.failed > 0 {
		st.ConsecutiveFailures++
		if st.ConsecutiveFailures == cfg.failAlertAfter {
			selfAlert(cfg.alertsFile, cfg.channel, st.ConsecutiveFailures, tally.lastErr.Error())
		}
	} else if waiting == "" {
		st.ConsecutiveFailures = 0
	}
	if !saveStateLogged(st) {
		return 1 // lines were sent but the cursor did not move: they will be sent again
	}
	housekeeping(&st)

	if sent > 0 && len(chans) == 0 {
		// The cursor moved anyway: a channel added later starts from new lines.
		logf("no channel configured; %d line(s) not sent", sent)
	} else if sent > 0 || tally.failed > 0 {
		msg := fmt.Sprintf("sent %d line(s)", sent)
		if remaining := len(pending) - sent; remaining > 0 {
			msg += fmt.Sprintf(", %d left for next run", remaining)
		}
		if tally.failed > 0 {
			msg += fmt.Sprintf("; %d failed attempt(s), consecutive failing runs: %d", tally.failed, st.ConsecutiveFailures)
		}
		logf("%s", msg)
	}
	if waiting != "" {
		logf("waiting to retry: %s", waiting)
	}
	if tally.failed > 0 {
		return 1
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
func selfAlert(path, channelDesc string, n int, errText string) {
	rec := fmt.Sprintf(`{"ts": %s, "src": "alert-dispatch", "kind": "dispatch_failing", "consecutive_failures": %d, "channel": %s, "error": %s}`,
		jsonString(time.Now().UTC().Format("2006-01-02T15:04:05Z")), n,
		jsonString(channelDesc), jsonString(clipRunes(errText, 300)))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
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
