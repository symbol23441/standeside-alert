package main

// web_conf.go is the configuration API the unified entry serves: one
// http.Handler built on a conf.Store, where every read and write of the
// configuration goes through the store — the same validated set, the same
// digest-based conflict check, the same backups the dispatcher uses.
//
//	newConfigHandler(conf.Open(conf.Options{Dir: dir}))
//
// It reuses what the page already had: GET / serves the embedded page, the
// match preview answers exactly what --preview prints, and the aggregate
// simulation answers exactly what --replay prints. Everything else is new and
// documented in docs/WEB-API.md, the contract the frontend builds against:
//
//	settings, channels, rules, aggregates, templates  — the four set files,
//	    read with their digest, written with the digest they were read at;
//	    a digest that no longer matches the disk is a 409, never a overwrite
//	    (plan m7), so a hand edit and a page save cannot lose each other.
//	channels/test                                     — test a channel from an
//	    unsaved form, or a saved one by id; nothing is written.
//	export/full, export/redacted                      — the whole set as a ZIP,
//	    with or without its credentials.
//	import/preview, import/apply                      — what a package would
//	    change, then the change, confirmed.
//	backups, backups/{name}, backups/{name}/restore   — the last five versions
//	    and putting one back.
//
// Queue impact: an import or restore that changes a channel's target, or
// drops it, would send its queued messages somewhere new. The preview names
// those instances and, when the caller wired QueueHooks, how many queued
// items they hold; applying without confirm=true is a 409. The hooks are the
// seam the dispatcher side of the unified entry fills in (count the affected
// queues; clear exactly the old-target fingerprints the operator confirmed,
// keeping whatever now matches the configuration); with no hooks — the
// standalone alert web — the preview still names the instances and the apply
// proceeds, and the running sender reconciles its queues from the
// configuration change on its next reload. NewRuntimeHandler wires the
// resident's own implementations in.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"standeside-alert/internal/aggregate"
	"standeside-alert/internal/channel"
	conf "standeside-alert/internal/config"
	"standeside-alert/internal/postproc"
)

// Caps on request bodies. A configuration set is a few kilobytes; a settings
// document far less. The archive cap is the same one readArchive enforces.
const (
	maxDocBytes    = 4 << 20
	maxImportBytes = 16 << 20
)

// QueueHooks connects the API to the sender's retry queues, for the confirm
// flow around an import or restore that affects queued messages. Both fields
// may be nil — the standalone web has no queues, and the running dispatcher
// reconciles its queues from the configuration change by itself.
type QueueHooks struct {
	// Count returns how many queued items the named channel instances hold.
	// ids are the instances the import or restore affects (their target
	// changed, or they are gone).
	Count func(ids []int) (int, error)
	// Clear drops the queued items of those instances, after the operator
	// confirmed the count the preview showed. It returns how many items went
	// away, for the reply to report.
	Clear func(ids []int) (int, error)
}

// ConfigOption customises NewConfigHandler.
type ConfigOption func(*configAPI)

// WithQueueHooks installs the queue seam. Without it the API reports the
// affected instances without a count and cleans nothing.
func WithQueueHooks(h QueueHooks) ConfigOption {
	return func(a *configAPI) { a.hooks = h }
}

// NewConfigHandler is the configuration page and its JSON API, all reads and
// writes through store. See the file comment and docs/WEB-API.md for the
// routes and their shapes.
func NewConfigHandler(store *conf.Store, opts ...ConfigOption) http.Handler {
	a := &configAPI{store: store}
	for _, opt := range opts {
		opt(a)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handlePage)
	mux.HandleFunc("GET /api/info", a.info)
	mux.HandleFunc("GET /api/config", a.configGet)

	mux.HandleFunc("GET /api/settings", a.settingsGet)
	mux.HandleFunc("PUT /api/settings", a.settingsPut)

	mux.HandleFunc("GET /api/channels", a.channelsGet)
	mux.HandleFunc("PUT /api/channels", a.channelsPut)
	mux.HandleFunc("POST /api/channels/test", a.channelTest)

	mux.HandleFunc("GET /api/rules", a.rulesGet)
	mux.HandleFunc("PUT /api/rules", a.rulesPut)

	mux.HandleFunc("GET /api/aggregates", a.aggregatesGet)
	mux.HandleFunc("PUT /api/aggregates", a.aggregatesPut)
	mux.HandleFunc("POST /api/aggregates/test", a.aggregatesTest)

	mux.HandleFunc("GET /api/templates", a.templatesGet)
	mux.HandleFunc("GET /api/templates/{name}", a.templateGet)
	mux.HandleFunc("PUT /api/templates/{name}", a.templatePut)
	mux.HandleFunc("DELETE /api/templates/{name}", a.templateDelete)

	mux.HandleFunc("POST /api/preview", a.previewPost)

	mux.HandleFunc("GET /api/export/full", a.exportFull)
	mux.HandleFunc("GET /api/export/redacted", a.exportRedacted)
	mux.HandleFunc("POST /api/import/preview", a.importPreview)
	mux.HandleFunc("POST /api/import/apply", a.importApply)

	mux.HandleFunc("GET /api/backups", a.backupsGet)
	mux.HandleFunc("GET /api/backups/{name}", a.backupGet)
	mux.HandleFunc("POST /api/backups/{name}/restore", a.backupRestore)

	a.mux = mux
	return a
}

// configAPI is the handler NewConfigHandler builds. ServeHTTP applies the
// access rules first, then the mux.
type configAPI struct {
	store *conf.Store
	hooks QueueHooks
	mux   *http.ServeMux
}

// ServeHTTP is the access gate every request passes before the routes.
func (a *configAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !gateRequest(w, r) {
		return
	}
	a.mux.ServeHTTP(w, r)
}

// gateRequest is the access rule every request passes before any route, the
// one the configuration API and the runtime API share:
//
//   - the Host header must be this machine's loopback; the page is served to
//     localhost only, by whatever name it resolves;
//   - a mutating request that carries an Origin header must name this
//     server's host and port. A page on another site can make this browser
//     POST to the loopback API; it cannot make the Origin lie.
//
// It writes the refusal itself and reports whether the request may continue.
func gateRequest(w http.ResponseWriter, r *http.Request) bool {
	if !loopbackHost(r.Host) {
		http.Error(w, "this page is only served to localhost\n", http.StatusForbidden)
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		if origin := r.Header.Get("Origin"); origin != "" && !originMatches(origin, r.Host) {
			http.Error(w, "cross-origin request refused\n", http.StatusForbidden)
			return false
		}
	}
	return true
}

// originMatches reports whether origin names this server: the same host and
// port as the request's Host header, compared without the scheme. An origin
// that does not parse, or has no host ("null"), matches nothing.
func originMatches(origin, hostport string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, hostport)
}

// ---------------------------------------------------------------- helpers

// errorBody is what every JSON API error looks like. Digest is set on a 409:
// the digest the server has now, so the client can re-read and retry.
type errorBody struct {
	Error  string `json:"error"`
	Digest string `json:"digest,omitempty"`
}

// failJSON writes a JSON error. Every answer a client branches on is JSON;
// the human-readable message is in the body, not a plain-text status line.
// It is shared by the configuration API and the runtime API, which answer
// with the same body shape.
func failJSON(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(errorBody{Error: msg})
}

// fail writes a JSON error.
func (a *configAPI) fail(w http.ResponseWriter, status int, msg string) {
	failJSON(w, status, msg)
}

// failConflict writes a 409 whose body carries the server's current digest.
func (a *configAPI) failConflict(w http.ResponseWriter, msg string) {
	// The disk may have changed under us: refresh so the digest the client
	// gets back is one it can actually continue from. If the files on disk
	// are broken, the old digest is still the better hint than none.
	_, _ = a.store.Reload()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(errorBody{Error: msg + ": reload the configuration and try again", Digest: a.store.Digest()})
}

// readJSON reads the request body (size-capped) and decodes it strictly into
// v: an unknown field, a wrong type, or an oversized body is a 400 and v is
// not to be used.
func (a *configAPI) readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDocBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body is larger than %d bytes", tooLarge.Limit))
			return false
		}
		a.fail(w, http.StatusBadRequest, err.Error())
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// saveNext applies next on top of the digest base the client read at. It
// writes the whole response — the new digest on 200, a 409 with the server's
// digest on a conflict, a 400 with the reason the set was rejected otherwise
// — and reports whether it saved. base must be there: the digest check is
// what keeps two writers from losing each other's changes, so a write that
// skips it is refused, not waved through.
func (a *configAPI) saveNext(w http.ResponseWriter, next *conf.Snapshot, base, summary string) bool {
	if base == "" {
		a.fail(w, http.StatusBadRequest, "the request must carry base, the digest the document was read at")
		return false
	}
	err := a.store.Save(next, base, summary)
	if err == nil {
		return true
	}
	if errors.Is(err, conf.ErrConflict) {
		a.failConflict(w, err.Error())
		return false
	}
	a.fail(w, http.StatusBadRequest, err.Error())
	return false
}

// refresh picks up hand edits before a read answers: a changed set that
// validates is swapped in, a broken one is an error and the previous set
// keeps running. The error text is what reload_error carries, so the page can
// say the files on disk are invalid while the API keeps serving the last good
// configuration.
func (a *configAPI) refresh() string {
	if _, err := a.store.Reload(); err != nil {
		return err.Error()
	}
	return ""
}

// resolved is the run configuration as the sender resolves it: settings.json
// with every ALERT_* environment override on top. Overrides are read-only
// input here too — nothing ever writes one back.
func (a *configAPI) resolved() conf.Resolved {
	return a.store.Current().Settings.Resolved(os.Getenv)
}

// location is the zone times are shown in: the resolved tz, nil for none.
func (a *configAPI) location() (*time.Location, error) {
	tz := a.resolved().TZ
	if tz == "" {
		return nil, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("timezone %q: %v", tz, err)
	}
	return loc, nil
}

// storeRules materialises the set's dispatch rules as a loaded *postproc.Rules:
// the entries and every template the set holds go to a fresh temporary
// directory — the templates under templates/, where Load looks — and
// postproc.Load compiles them exactly the way the dispatcher compiles the
// files. The cleanup removes that directory; callers run it even after an
// error.
func (a *configAPI) storeRules() (*postproc.Rules, func(), error) {
	snap := a.store.Current()
	dir, err := os.MkdirTemp("", "alert-web-rules-")
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	tmplDir := filepath.Join(dir, "templates")
	if err := os.MkdirAll(tmplDir, 0o700); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	for name, text := range snap.Templates {
		if err := os.WriteFile(filepath.Join(tmplDir, name), []byte(text), 0o600); err != nil {
			cleanup()
			return nil, func() {}, err
		}
	}
	data, err := postproc.MarshalRules(snap.Rules)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "rules.json"), data, 0o600); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	loc, err := a.location()
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	rs, err := postproc.Load(filepath.Join(dir, "rules.json"), postproc.Options{Location: loc})
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	return rs, cleanup, nil
}

// affectedIDs is the channel instance ids of a change list.
func affectedIDs(changed []conf.ChannelChange) []int {
	ids := make([]int, len(changed))
	for i, c := range changed {
		ids[i] = c.ID
	}
	return ids
}

// queueImpact is the part of a preview answer the QueueHooks fill in: how
// many queued items the affected instances hold, when someone is keeping
// count. QueueCount is nil when there is no count to give — no hooks, or the
// counter itself failed (QueueError then says why).
type queueImpact struct {
	QueueCount *int   `json:"queue_count"`
	QueueError string `json:"queue_error,omitempty"`
}

// addQueueCount fills the queue part of a preview from the hooks.
func (a *configAPI) addQueueCount(q *queueImpact, changed []conf.ChannelChange) {
	if len(changed) == 0 || a.hooks.Count == nil {
		return
	}
	n, err := a.hooks.Count(affectedIDs(changed))
	if err != nil {
		q.QueueError = err.Error()
		return
	}
	q.QueueCount = &n
}

// needsConfirm writes the 409 an apply gets when it would change queued
// messages and the body did not say confirm: the client is to show what is
// affected — and how many items are queued, when it can know — and ask.
func (a *configAPI) needsConfirm(w http.ResponseWriter, changed []conf.ChannelChange) {
	q := queueImpact{}
	a.addQueueCount(&q, changed)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(struct {
		Error    string               `json:"error"`
		Affected []conf.ChannelChange `json:"affected"`
		queueImpact
	}{
		Error:       "this change affects queued messages; send it again with confirm=true after showing what is affected",
		Affected:    changed,
		queueImpact: q,
	})
}

// ---------------------------------------------------------------- info

// infoDoc identifies the page: which machine and directory it edits, which
// set version it serves, whether a token is required.
type infoDoc struct {
	Host          string    `json:"host"`
	ConfigDir     string    `json:"config_dir"`
	Digest        string    `json:"digest"`
	Version       string    `json:"version"`
	TokenRequired bool      `json:"token_required"`
	Now           time.Time `json:"now"`
}

func (a *configAPI) info(w http.ResponseWriter, r *http.Request) {
	a.refresh()
	host, _ := os.Hostname()
	writeJSON(w, infoDoc{
		Host:          host,
		ConfigDir:     a.store.Dir(),
		Digest:        a.store.Digest(),
		Version:       version,
		TokenRequired: false,
		Now:           time.Now(),
	})
}

// ---------------------------------------------------------------- whole set

// configDoc is the whole set in one answer, what a page loads once and then
// edits section by section. settings is what settings.json holds (a key left
// out is unset, its default applies); channels carries the instances; rules
// the ordered entries; aggregates the aggregates.json array as it is stored;
// templates the template names.
type configDoc struct {
	Digest      string `json:"digest"`
	ReloadError string `json:"reload_error,omitempty"`

	Settings     map[string]string       `json:"settings"`
	Channels     []channelInstance       `json:"channels"`
	NextID       int                     `json:"next_id"`
	Rules        []postproc.RuleEntry    `json:"rules"`
	Aggregates   json.RawMessage         `json:"aggregates"`
	Templates    []string                `json:"templates"`
	Groups       []channel.Group         `json:"groups"`
	Declarations map[string][]channelVar `json:"declarations"`
}

func (a *configAPI) configGet(w http.ResponseWriter, r *http.Request) {
	reloadErr := a.refresh()
	snap := a.store.Current()
	doc := configDoc{
		Digest:       a.store.Digest(),
		ReloadError:  reloadErr,
		Settings:     settingsValues(snap.Settings),
		Channels:     instanceViews(snap.Channels),
		NextID:       snap.NextID,
		Rules:        nonNilRules(snap.Rules),
		Aggregates:   json.RawMessage(snap.Aggregates),
		Templates:    sortedNames(snap.Templates),
		Groups:       channel.Groups,
		Declarations: channelDeclarations(),
	}
	writeJSON(w, doc)
}

// sortedNames is a map's keys, sorted.
func sortedNames(m map[string]string) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// nonNilRules marshals an empty list, not null, for a set without rules.
func nonNilRules(rules []postproc.RuleEntry) []postproc.RuleEntry {
	if rules == nil {
		return []postproc.RuleEntry{}
	}
	return rules
}

// ---------------------------------------------------------------- settings

// configSettingDesc is one editable run parameter of settings.json, as the
// basic-settings section renders it. Key is the settings.json field name.
type configSettingDesc struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Hint  string `json:"hint"`
	Group string `json:"group"` // "common" | "retry" | "alerts"
	Kind  string `json:"kind"`  // "int" | "bool" | "tz"
	Unit  string `json:"unit,omitempty"`
}

// configSettings is every parameter the page edits, in page order. The four
// path and listen fields are not here: the page shows them read-only (see
// settingsFixed) because changing them from the page could cut the page off,
// and the writers depend on alerts_file.
var configSettings = []configSettingDesc{
	{Key: "tz", Label: "时区", Hint: "消息里的时间按它显示，定期计数的整点和零点也按它对齐。留空则时间照原样显示、时段按 UTC", Group: "common", Kind: "tz"},
	{Key: "batch_max", Label: "每轮最多处理", Hint: "发送方每轮最多发送这么多条；超出的留到下一轮", Group: "common", Kind: "int", Unit: "条"},
	{Key: "min_interval_ms", Label: "两条消息的间隔", Hint: "给限流的机器人留出间隔；0 表示不等待", Group: "common", Kind: "int", Unit: "毫秒"},
	{Key: "max_msg_bytes", Label: "单条消息上限", Hint: "超过的部分截断并注明", Group: "common", Kind: "int", Unit: "字节"},

	{Key: "retry_max", Label: "最多重试", Hint: "一条消息发给一个渠道失败这么多次后放弃；0 表示一直重试", Group: "retry", Kind: "int", Unit: "次"},
	{Key: "retry_backoff_sec", Label: "首次重试等待", Hint: "之后每次翻倍", Group: "retry", Kind: "int", Unit: "秒"},
	{Key: "retry_backoff_max_sec", Label: "重试等待上限", Hint: "", Group: "retry", Kind: "int", Unit: "秒"},
	{Key: "retry_queue_max", Label: "每个渠道最多排队", Hint: "失败待重试的消息超过这个数时丢弃最旧的", Group: "retry", Kind: "int", Unit: "条"},
	{Key: "fail_alert_after", Label: "连续失败多少轮后自报", Hint: "发送方自己写一条 dispatch_failing 告警", Group: "retry", Kind: "int", Unit: "轮"},

	{Key: "rotate", Label: "自动轮转告警文件", Hint: "关闭后交给外部工具（如 logrotate）", Group: "alerts", Kind: "bool"},
	{Key: "rotate_max_bytes", Label: "文件超过多大时轮转", Hint: "每天也会轮转一次", Group: "alerts", Kind: "int", Unit: "字节"},
	{Key: "retain_days", Label: "旧文件保留", Hint: "", Group: "alerts", Kind: "int", Unit: "天"},
	{Key: "compress", Label: "压缩旧文件", Hint: "", Group: "alerts", Kind: "bool"},
}

// settingEnvNames is the ALERT_* environment variable that overrides each
// settings.json field. The keys are the same names the page edits plus the
// read-only ones.
var settingEnvNames = map[string]string{
	"tz": "ALERT_TZ", "batch_max": "ALERT_BATCH_MAX",
	"min_interval_ms": "ALERT_MIN_INTERVAL_MS", "max_msg_bytes": "ALERT_MAX_MSG_BYTES",
	"retry_max": "ALERT_RETRY_MAX", "retry_backoff_sec": "ALERT_RETRY_BACKOFF_SEC",
	"retry_backoff_max_sec": "ALERT_RETRY_BACKOFF_MAX_SEC", "retry_queue_max": "ALERT_RETRY_QUEUE_MAX",
	"fail_alert_after": "ALERT_FAIL_ALERT_AFTER", "rotate": "ALERT_ROTATE",
	"rotate_max_bytes": "ALERT_ROTATE_MAX_BYTES", "retain_days": "ALERT_RETAIN_DAYS",
	"compress": "ALERT_COMPRESS", "alerts_file": "ALERTS_FILE",
	"state_file": "ALERT_STATE_FILE", "sent_log": "ALERT_SENT_LOG",
	"web_listen": "ALERT_WEB_LISTEN", "web_token": "ALERT_WEB_TOKEN",
}

// editableSettings is the set configSettings keys: what PUT /api/settings
// accepts. A key outside it — a path or the listen address — is refused.
var editableSettings = func() map[string]bool {
	m := map[string]bool{}
	for _, d := range configSettings {
		m[d.Key] = true
	}
	return m
}()

// settingsItem is one editable parameter with the value saved in
// settings.json ("" when unset, the default applies), the default, and the
// environment variable that overrides both when one is set.
type settingsItem struct {
	configSettingDesc
	Value         string `json:"value"`
	Default       string `json:"default"`
	EnvOverridden bool   `json:"env_overridden"`
}

// settingsFixed is a value the page shows but does not edit.
type settingsFixed struct {
	Key           string `json:"key"`
	Label         string `json:"label"`
	Value         string `json:"value"`
	Hint          string `json:"hint"`
	EnvOverridden bool   `json:"env_overridden"`
}

type settingsDoc struct {
	Digest      string          `json:"digest"`
	ReloadError string          `json:"reload_error,omitempty"`
	Items       []settingsItem  `json:"items"`
	Fixed       []settingsFixed `json:"fixed"`
}

func (a *configAPI) settingsGet(w http.ResponseWriter, r *http.Request) {
	reloadErr := a.refresh()
	snap := a.store.Current()
	resolved := snap.Settings.Resolved(os.Getenv)
	defaults := conf.Settings{}.Resolved(func(string) string { return "" })
	values := settingsValues(snap.Settings)
	defaultValues := resolvedValues(defaults)
	doc := settingsDoc{Digest: a.store.Digest(), ReloadError: reloadErr}
	for _, d := range configSettings {
		doc.Items = append(doc.Items, settingsItem{
			configSettingDesc: d,
			Value:             values[d.Key],
			Default:           defaultValues[d.Key],
			EnvOverridden:     os.Getenv(settingEnvNames[d.Key]) != "",
		})
	}
	doc.Fixed = []settingsFixed{
		{Key: "alerts_file", Label: "告警文件", Value: resolved.AlertsFile, Hint: "写入方也往这里写。要换位置，需同时改写入方的 ALERTS_FILE", EnvOverridden: os.Getenv("ALERTS_FILE") != ""},
		{Key: "state_file", Label: "游标与队列状态文件", Value: resolved.StateFile, Hint: "发送方断点续传靠它，跟着告警文件所在目录"},
		{Key: "sent_log", Label: "已发送记录", Value: resolved.SentLog, Hint: "file 渠道的默认输出"},
		{Key: "web_listen", Label: "网页监听地址", Value: resolved.WebListen, Hint: "只允许回环地址"},
	}
	writeJSON(w, doc)
}

// settingsPut replaces settings.json's values with the ones in the body. A
// key the page does not edit is a 400; an explicit null clears a value. The
// whole set is validated before anything is written, so a bad timezone or a
// negative count is refused without touching the file.
func (a *configAPI) settingsPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Base     string                     `json:"base"`
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if !a.readJSON(w, r, &req) {
		return
	}
	next := a.store.Current().Clone()
	merged, err := mergeSettings(next.Settings, req.Settings)
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	next.Settings = merged
	if !a.saveNext(w, next, req.Base, "save settings") {
		return
	}
	writeJSON(w, struct {
		Digest string `json:"digest"`
	}{Digest: a.store.Digest()})
}

// mergeSettings applies patch to cur field by field and returns the result.
// Keys the page does not edit are refused; null clears. An unknown field or a
// wrong-typed value is an error naming the field.
func mergeSettings(cur conf.Settings, patch map[string]json.RawMessage) (conf.Settings, error) {
	for key := range patch {
		if !editableSettings[key] {
			return cur, fmt.Errorf("%s is not a setting this page edits", key)
		}
	}
	base, err := json.Marshal(cur)
	if err != nil {
		return cur, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(base, &m); err != nil {
		return cur, err
	}
	for key, v := range patch {
		if string(v) == "null" {
			delete(m, key)
			continue
		}
		m[key] = v
	}
	merged, err := json.Marshal(m)
	if err != nil {
		return cur, err
	}
	var out conf.Settings
	dec := json.NewDecoder(bytes.NewReader(merged))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return cur, err
	}
	return out, nil
}

// settingsValues is what settings.json holds as display strings: a field
// unset (or set empty, which is the same thing) is left out, so the page
// falls back to Default.
func settingsValues(s conf.Settings) map[string]string {
	out := map[string]string{}
	str := func(key string, p *string) {
		if p != nil && *p != "" {
			out[key] = *p
		}
	}
	num := func(key string, p *int) {
		if p != nil {
			out[key] = strconv.Itoa(*p)
		}
	}
	num64 := func(key string, p *int64) {
		if p != nil {
			out[key] = strconv.FormatInt(*p, 10)
		}
	}
	str("tz", s.TZ)
	num("batch_max", s.BatchMax)
	num("min_interval_ms", s.MinIntervalMs)
	num("max_msg_bytes", s.MaxMsgBytes)
	num("retry_max", s.RetryMax)
	num("retry_backoff_sec", s.RetryBackoffSec)
	num("retry_backoff_max_sec", s.RetryBackoffMaxSec)
	num("retry_queue_max", s.RetryQueueMax)
	num("fail_alert_after", s.FailAlertAfter)
	if s.Rotate != nil {
		out["rotate"] = boolText(*s.Rotate)
	}
	num64("rotate_max_bytes", s.RotateMaxBytes)
	num("retain_days", s.RetainDays)
	if s.Compress != nil {
		out["compress"] = boolText(*s.Compress)
	}
	return out
}

func boolText(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// resolvedValues is the same strings for an already-resolved configuration.
func resolvedValues(r conf.Resolved) map[string]string {
	return map[string]string{
		"tz": r.TZ, "batch_max": strconv.Itoa(r.BatchMax),
		"min_interval_ms": strconv.Itoa(r.MinIntervalMs), "max_msg_bytes": strconv.Itoa(r.MaxMsgBytes),
		"retry_max": strconv.Itoa(r.RetryMax), "retry_backoff_sec": strconv.Itoa(r.RetryBackoffSec),
		"retry_backoff_max_sec": strconv.Itoa(r.RetryBackoffMaxSec), "retry_queue_max": strconv.Itoa(r.RetryQueueMax),
		"fail_alert_after": strconv.Itoa(r.FailAlertAfter), "rotate": boolText(r.Rotate),
		"rotate_max_bytes": strconv.FormatInt(r.RotateMaxBytes, 10), "retain_days": strconv.Itoa(r.RetainDays),
		"compress": boolText(r.Compress),
	}
}

// ---------------------------------------------------------------- channels

// channelVar is one declared variable of a channel type, for the editor.
type channelVar struct {
	Name     string `json:"name"`
	Desc     string `json:"desc"`
	Required bool   `json:"required"`
	Secret   bool   `json:"secret"`
	Default  string `json:"default"`
	Shared   bool   `json:"shared"`
}

// channelInstance is one saved channel: its stable numeric id — the only
// thing rules and previews name it by — its display name, type, whether it
// takes part in delivery, and its saved values. MissingRequired lists the
// required variables neither the config nor the environment provides;
// EnvProvided lists the ones the environment overrides, where a saved edit
// would not take effect.
type channelInstance struct {
	ID              int               `json:"id"`
	Name            string            `json:"name"`
	Type            string            `json:"type"`
	Enabled         bool              `json:"enabled"`
	Config          map[string]string `json:"config"`
	MissingRequired []string          `json:"missing_required,omitempty"`
	EnvProvided     []string          `json:"env_provided,omitempty"`
}

type channelsDoc struct {
	Digest       string                  `json:"digest"`
	ReloadError  string                  `json:"reload_error,omitempty"`
	NextID       int                     `json:"next_id"`
	Channels     []channelInstance       `json:"channels"`
	Groups       []channel.Group         `json:"groups"`
	Declarations map[string][]channelVar `json:"declarations"`
}

// channelDeclarations is every type's declared variables, for the editors.
func channelDeclarations() map[string][]channelVar {
	out := map[string][]channelVar{}
	for _, name := range channel.Names() {
		for _, v := range channel.Declarations(name) {
			if v.Internal {
				continue
			}
			out[name] = append(out[name], channelVar{
				Name: v.Name, Desc: v.Desc, Required: v.Required, Secret: v.Secret,
				Default: v.Default, Shared: v.Shared,
			})
		}
	}
	return out
}

// instanceViews is the page's cards for a set's channels, in file order.
func instanceViews(channels []conf.Channel) []channelInstance {
	out := make([]channelInstance, 0, len(channels))
	for _, c := range channels {
		out = append(out, channelInstance{
			ID:              c.ID,
			Name:            c.Name,
			Type:            c.Type,
			Enabled:         c.IsEnabled(),
			Config:          c.Config,
			MissingRequired: conf.MissingRequired(c, os.Getenv),
			EnvProvided:     envProvided(c, os.Getenv),
		})
	}
	return out
}

// envProvided lists the instance's variables the environment overrides: the
// runtime value is the environment's, so an edit to these would not take
// effect (and is never written back either).
func envProvided(c conf.Channel, getenv func(string) string) []string {
	vars, ok := channel.Vars(c.Type)
	if !ok {
		return nil
	}
	var out []string
	for _, v := range vars {
		if v.Internal {
			continue
		}
		if getenv(channel.InstanceVar(v.Name, c.ID)) != "" || (v.Shared && getenv(v.Name) != "") {
			out = append(out, v.Name)
		}
	}
	return out
}

func (a *configAPI) channelsGet(w http.ResponseWriter, r *http.Request) {
	reloadErr := a.refresh()
	doc := channelsDoc{
		Digest:       a.store.Digest(),
		ReloadError:  reloadErr,
		NextID:       a.store.Current().NextID,
		Channels:     instanceViews(a.store.Current().Channels),
		Groups:       channel.Groups,
		Declarations: channelDeclarations(),
	}
	writeJSON(w, doc)
}

// channelsPut replaces the whole instance list, the way the page's 保存 does:
// entries with id 0 (a copy, a new card) get the next ids from the counter,
// and the counter only grows. A channel a rule still sends to cannot be
// dropped from the list — the refusal names the rules, so the page can point
// at them. The whole set is validated with the new list before anything is
// written.
func (a *configAPI) channelsPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Base     string `json:"base"`
		NextID   int    `json:"next_id"`
		Channels []struct {
			ID      int               `json:"id"`
			Name    string            `json:"name"`
			Type    string            `json:"type"`
			Enabled *bool             `json:"enabled"`
			Config  map[string]string `json:"config"`
		} `json:"channels"`
	}
	if !a.readJSON(w, r, &req) {
		return
	}
	snap := a.store.Current()
	next := snap.Clone()
	nextID := req.NextID
	if nextID <= 0 {
		nextID = snap.NextID
	}
	channels := make([]conf.Channel, 0, len(req.Channels))
	seen := map[int]bool{}
	for i, e := range req.Channels {
		id := e.ID
		if id == 0 {
			id = nextID
			nextID++
		}
		if seen[id] {
			a.fail(w, http.StatusBadRequest, fmt.Sprintf("channel %d in the list: id %d is used twice", i+1, id))
			return
		}
		seen[id] = true
		channels = append(channels, conf.Channel{
			ID: id, Name: e.Name, Type: e.Type, Enabled: e.Enabled, Config: e.Config,
		})
	}
	if err := checkChannelRefs(snap, channels); err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	maxID := 0
	for _, c := range channels {
		if c.ID > maxID {
			maxID = c.ID
		}
	}
	if nextID <= maxID {
		nextID = maxID + 1
	}
	next.Channels = channels
	next.NextID = nextID
	if !a.saveNext(w, next, req.Base, fmt.Sprintf("save channels (%d)", len(channels))) {
		return
	}
	writeJSON(w, channelsDoc{
		Digest:       a.store.Digest(),
		NextID:       a.store.Current().NextID,
		Channels:     instanceViews(a.store.Current().Channels),
		Groups:       channel.Groups,
		Declarations: channelDeclarations(),
	})
}

// checkChannelRefs refuses a list that drops a channel a rule still sends to,
// naming the rules, before the store's whole-set validation would.
func checkChannelRefs(snap *conf.Snapshot, next []conf.Channel) error {
	kept := map[int]bool{}
	for _, c := range next {
		kept[c.ID] = true
	}
	byName := map[int]string{}
	for _, c := range snap.Channels {
		byName[c.ID] = c.Name
	}
	refs := map[int][]int{}
	for i, r := range snap.Rules {
		for _, id := range r.To {
			if !kept[id] {
				refs[id] = append(refs[id], i+1)
			}
		}
	}
	ids := make([]int, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		return fmt.Errorf("channel #%d (%s) is referenced by rule %s; change or delete the rule first", id, byName[id], joinNums(refs[id]))
	}
	return nil
}

// channelTestBody is POST /api/channels/test: either id, to test a saved
// instance as it stands, or type and config, to test what an unsaved form
// holds before saving it. The send is the same one --test does — one test
// message, no alerts file, no cursor, no queue.
type channelTestBody struct {
	ID     int               `json:"id"`
	Type   string            `json:"type"`
	Config map[string]string `json:"config"`
}

func (a *configAPI) channelTest(w http.ResponseWriter, r *http.Request) {
	var body channelTestBody
	if !a.readJSON(w, r, &body) {
		return
	}
	var c conf.Channel
	if body.ID > 0 {
		saved, ok := a.store.Current().Channel(body.ID)
		if !ok {
			a.fail(w, http.StatusNotFound, fmt.Sprintf("no channel #%d", body.ID))
			return
		}
		c = saved
	} else {
		if body.Type == "" {
			a.fail(w, http.StatusBadRequest, "the body needs either id or type")
			return
		}
		c = conf.Channel{Type: body.Type, Config: body.Config}
		if _, ok := channel.Vars(c.Type); !ok {
			a.fail(w, http.StatusBadRequest, fmt.Sprintf("type %q is not a channel; known: %v", c.Type, channel.Names()))
			return
		}
		for key := range c.Config {
			if !declaredVar(c.Type, key) {
				a.fail(w, http.StatusBadRequest, fmt.Sprintf("config key %q is not one %s reads", key, c.Type))
				return
			}
		}
	}
	env := conf.InstanceEnv(c, channel.FromEnviron())
	err := sendTestEnv(env)
	reply := struct {
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
	}{OK: err == nil}
	if err != nil {
		reply.Error = err.Error()
	}
	writeJSON(w, reply)
}

// declaredVar reports whether name is a variable typ declares and the page
// may set (the internal ones are set by the program).
func declaredVar(typ, name string) bool {
	vars, ok := channel.Vars(typ)
	if !ok {
		return false
	}
	for _, v := range vars {
		if v.Name == name {
			return !v.Internal
		}
	}
	return false
}

// ---------------------------------------------------------------- rules

type rulesDoc struct {
	Digest      string               `json:"digest"`
	ReloadError string               `json:"reload_error,omitempty"`
	Rules       []postproc.RuleEntry `json:"rules"`
}

func (a *configAPI) rulesGet(w http.ResponseWriter, r *http.Request) {
	reloadErr := a.refresh()
	writeJSON(w, rulesDoc{
		Digest:      a.store.Digest(),
		ReloadError: reloadErr,
		Rules:       nonNilRules(a.store.Current().Rules),
	})
}

// rulesPut replaces the ordered dispatch rules. The whole set is validated
// with the new rules — targets against the channels there are, templates
// against the templates there are — so a rule naming a missing channel or a
// missing template is a 400 that says which rule and which entry.
func (a *configAPI) rulesPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Base  string               `json:"base"`
		Rules []postproc.RuleEntry `json:"rules"`
	}
	if !a.readJSON(w, r, &req) {
		return
	}
	next := a.store.Current().Clone()
	next.Rules = req.Rules
	if !a.saveNext(w, next, req.Base, fmt.Sprintf("save rules (%d)", len(req.Rules))) {
		return
	}
	writeJSON(w, struct {
		Digest string `json:"digest"`
	}{Digest: a.store.Digest()})
}

// ---------------------------------------------------------------- aggregates

type aggregatesDoc struct {
	Digest      string          `json:"digest"`
	ReloadError string          `json:"reload_error,omitempty"`
	Aggregates  json.RawMessage `json:"aggregates"`
}

func (a *configAPI) aggregatesGet(w http.ResponseWriter, r *http.Request) {
	reloadErr := a.refresh()
	writeJSON(w, aggregatesDoc{
		Digest:      a.store.Digest(),
		ReloadError: reloadErr,
		Aggregates:  json.RawMessage(a.store.Current().Aggregates),
	})
}

// aggregatesPut replaces the aggregate rules. The bytes are checked the way
// the dispatcher checks them first, so the error is about the rule, and then
// the whole set is validated and saved.
func (a *configAPI) aggregatesPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Base       string          `json:"base"`
		Aggregates json.RawMessage `json:"aggregates"`
	}
	if !a.readJSON(w, r, &req) {
		return
	}
	if err := aggregate.Check(req.Aggregates); err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	next := a.store.Current().Clone()
	next.Aggregates = req.Aggregates
	if !a.saveNext(w, next, req.Base, "save aggregates") {
		return
	}
	writeJSON(w, struct {
		Digest string `json:"digest"`
	}{Digest: a.store.Digest()})
}

// aggregatesTest runs the alerts in the body through the aggregate rules in
// the body (saved or not) and the set's dispatch rules, and answers with
// exactly what --replay would print. It sends nothing and touches no state.
func (a *configAPI) aggregatesTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Rules  json.RawMessage `json:"rules"`
		Alerts string          `json:"alerts"`
	}
	if !a.readJSON(w, r, &req) {
		return
	}
	a.refresh()
	loc, err := a.location()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	trial, err := aggregate.Parse(req.Rules, loc)
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	rs, cleanup, err := a.storeRules()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer cleanup()
	// The replay code reads the dispatcher's globals; swap them in for this
	// one simulation, the way the previous handler did.
	replayMu.Lock()
	defer replayMu.Unlock()
	oldRules, oldAggs := rules, aggs
	oldMax := cfg.maxMsgBytes
	rules, aggs = rs, trial
	cfg.maxMsgBytes = a.resolved().MaxMsgBytes
	defer func() {
		rules, aggs = oldRules, oldAggs
		cfg.maxMsgBytes = oldMax
	}()
	var out, errw bytes.Buffer
	if replayLoaded(strings.NewReader(req.Alerts), 0, &out, &errw) != 0 {
		a.fail(w, http.StatusBadRequest, errw.String())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(out.Bytes())
}

// ---------------------------------------------------------------- templates

type templatesDoc struct {
	Digest      string   `json:"digest"`
	ReloadError string   `json:"reload_error,omitempty"`
	Templates   []string `json:"templates"`
}

func (a *configAPI) templatesGet(w http.ResponseWriter, r *http.Request) {
	reloadErr := a.refresh()
	writeJSON(w, templatesDoc{
		Digest:      a.store.Digest(),
		ReloadError: reloadErr,
		Templates:   sortedNames(a.store.Current().Templates),
	})
}

func (a *configAPI) templateGet(w http.ResponseWriter, r *http.Request) {
	name, ok := templateName(w, r)
	if !ok {
		return
	}
	a.refresh()
	text, found := a.store.Current().Templates[name]
	if !found {
		http.Error(w, "no such template\n", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(text))
}

// templatePut saves one template from the raw text body. The digest it was
// read at goes in the base query parameter, the same conflict rule as every
// other write.
func (a *configAPI) templatePut(w http.ResponseWriter, r *http.Request) {
	name, ok := templateName(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDocBytes))
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := postproc.CheckTemplate(string(body)); err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	next := a.store.Current().Clone()
	if next.Templates == nil {
		next.Templates = map[string]string{}
	}
	next.Templates[name] = string(body)
	if !a.saveNext(w, next, r.URL.Query().Get("base"), "save template "+name) {
		return
	}
	writeJSON(w, struct {
		Digest string `json:"digest"`
	}{Digest: a.store.Digest()})
}

// templateDelete removes one template. A rule that still names it is a 409
// listing the rules, before the store's whole-set validation would refuse.
func (a *configAPI) templateDelete(w http.ResponseWriter, r *http.Request) {
	name, ok := templateName(w, r)
	if !ok {
		return
	}
	snap := a.store.Current()
	if ns := ruleReferences(snap.Rules, name); len(ns) > 0 {
		a.fail(w, http.StatusConflict, fmt.Sprintf("template %s is used by rule %s; change or delete the rule first", name, joinNums(ns)))
		return
	}
	next := snap.Clone()
	delete(next.Templates, name)
	if !a.saveNext(w, next, r.URL.Query().Get("base"), "delete template "+name) {
		return
	}
	writeJSON(w, struct {
		Digest string `json:"digest"`
	}{Digest: a.store.Digest()})
}

// ruleReferences is the 1-based numbers of the rules that name template.
func ruleReferences(entries []postproc.RuleEntry, template string) []int {
	var ns []int
	for i, e := range entries {
		if e.Template == template {
			ns = append(ns, i+1)
		}
	}
	return ns
}

// ---------------------------------------------------------------- preview

// previewPost answers with exactly what --preview would print for the alert
// line in the body, from the set's rules and templates as they stand now.
func (a *configAPI) previewPost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDocBytes))
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	a.refresh()
	rs, cleanup, err := a.storeRules()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer cleanup()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writePreview(w, previewOf(string(body), rs, a.resolved().MaxMsgBytes))
}

// ---------------------------------------------------------------- export

func (a *configAPI) exportFull(w http.ResponseWriter, r *http.Request) {
	a.export(w, r, false)
}

func (a *configAPI) exportRedacted(w http.ResponseWriter, r *http.Request) {
	a.export(w, r, true)
}

// export serves the whole set as a ZIP download. The full one carries the
// credentials — that is what the page must say before offering it; the
// redacted one has the Secret values, the web_token and URL userinfos gone.
func (a *configAPI) export(w http.ResponseWriter, r *http.Request, redacted bool) {
	data, err := a.store.ExportArchive(redacted)
	if err != nil {
		a.fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	kind := "full"
	if redacted {
		kind = "redacted"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="alert-config-%s-%s.zip"`, kind, time.Now().UTC().Format("20060102T150405Z")))
	w.Write(data)
}

// ---------------------------------------------------------------- import

// importPreviewReply is POST /api/import/preview's answer: what the package
// holds and would change, plus the queue count when someone is counting.
type importPreviewReply struct {
	conf.ImportPreview
	queueImpact
}

// queueCleared is the part of an apply or restore answer that reports what
// the confirmed change cleaned: how many queued items went away (nil when
// there was nothing to clean, or nothing to count them with), and the error
// when the cleaning itself failed — the apply stands either way, and the
// sender reconciles what is left on its next round.
type queueCleared struct {
	QueueCleared *int   `json:"queue_cleared,omitempty"`
	QueueError   string `json:"queue_error,omitempty"`
}

// importApplyReply is POST /api/import/apply's answer: the set that now
// runs, what was disabled for missing credentials, and whether the affected
// queues were cleaned.
type importApplyReply struct {
	Digest          string                 `json:"digest"`
	Redacted        bool                   `json:"redacted"`
	Disabled        []conf.TransferChannel `json:"disabled"`
	Affected        []conf.ChannelChange   `json:"affected"`
	AggregatesReset []string               `json:"aggregates_reset"`
	queueCleared
}

// readArchiveForm reads the multipart upload both import endpoints take:
// the archive field (the ZIP), optional base (the digest for the conflict
// check) and confirm (an explicit yes to cleaning affected queues).
func (a *configAPI) readArchiveForm(w http.ResponseWriter, r *http.Request) (data []byte, base string, confirm bool, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes)
	if err := r.ParseMultipartForm(maxImportBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the upload is larger than %d bytes", tooLarge.Limit))
			return nil, "", false, false
		}
		a.fail(w, http.StatusBadRequest, "multipart/form-data with an \"archive\" file field is required: "+err.Error())
		return nil, "", false, false
	}
	file, _, err := r.FormFile("archive")
	if err != nil {
		a.fail(w, http.StatusBadRequest, `multipart form field "archive" (the ZIP file) is required: `+err.Error())
		return nil, "", false, false
	}
	defer file.Close()
	data, err = io.ReadAll(file)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the upload is larger than %d bytes", tooLarge.Limit))
			return nil, "", false, false
		}
		a.fail(w, http.StatusBadRequest, "reading the archive: "+err.Error())
		return nil, "", false, false
	}
	base = r.FormValue("base")
	confirm = r.FormValue("confirm") == "1" || r.FormValue("confirm") == "true"
	return data, base, confirm, true
}

// importPreview reads an uploaded package and reports what importing it
// would do. Nothing is written.
func (a *configAPI) importPreview(w http.ResponseWriter, r *http.Request) {
	data, _, _, ok := a.readArchiveForm(w, r)
	if !ok {
		return
	}
	p, err := a.store.ImportPreview(data, os.Getenv)
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply := importPreviewReply{ImportPreview: *p}
	a.addQueueCount(&reply.queueImpact, p.Affected)
	writeJSON(w, reply)
}

// importApply replaces the whole set with the package's contents. When the
// change affects queued messages, the body must carry confirm=true — the
// answer to the count the preview showed — and afterwards the queue hooks
// clear exactly those queues.
func (a *configAPI) importApply(w http.ResponseWriter, r *http.Request) {
	data, base, confirm, ok := a.readArchiveForm(w, r)
	if !ok {
		return
	}
	if base == "" {
		a.fail(w, http.StatusBadRequest, "the form must carry base, the digest the configuration was read at")
		return
	}
	preview, err := a.store.ImportPreview(data, os.Getenv)
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(preview.Affected) > 0 && !confirm {
		a.needsConfirm(w, preview.Affected)
		return
	}
	report, err := a.store.Import(data, base, os.Getenv)
	if err != nil {
		if errors.Is(err, conf.ErrConflict) {
			a.failConflict(w, err.Error())
			return
		}
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply := importApplyReply{
		Digest:          a.store.Digest(),
		Redacted:        report.Redacted,
		Disabled:        report.Disabled,
		Affected:        report.Affected,
		AggregatesReset: report.AggregatesReset,
	}
	a.clearQueues(&reply.queueCleared, report.Affected)
	writeJSON(w, reply)
}

// clearQueues runs the Clear hook for the affected instances, after the
// confirmed apply. A failure is reported but does not undo the apply: the
// configuration is committed, and the queues are the sender's to reconcile.
func (a *configAPI) clearQueues(q *queueCleared, changed []conf.ChannelChange) {
	if len(changed) == 0 || a.hooks.Clear == nil {
		return
	}
	n, err := a.hooks.Clear(affectedIDs(changed))
	if err != nil {
		q.QueueError = err.Error()
		return
	}
	q.QueueCleared = &n
}

// ---------------------------------------------------------------- backups

// backupInfo is one kept version: its directory name, when it was taken and
// the change summary the save before it carried.
type backupInfo struct {
	Name    string    `json:"name"`
	Time    time.Time `json:"time"`
	Summary string    `json:"summary"`
}

type backupsDoc struct {
	Digest  string       `json:"digest"`
	Backups []backupInfo `json:"backups"`
}

func (a *configAPI) backupsGet(w http.ResponseWriter, r *http.Request) {
	bs, err := a.store.Backups()
	if err != nil {
		a.fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	doc := backupsDoc{Digest: a.store.Digest(), Backups: []backupInfo{}}
	for _, b := range bs {
		doc.Backups = append(doc.Backups, backupInfo{Name: b.Name, Time: b.Time, Summary: b.Summary})
	}
	writeJSON(w, doc)
}

// backupGet is a restore preview: what the version holds and what restoring
// it would do to queued messages and aggregate state.
func (a *configAPI) backupGet(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	found, err := a.hasBackup(name)
	if err != nil {
		a.fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		a.fail(w, http.StatusNotFound, fmt.Sprintf("no backup %q", name))
		return
	}
	p, err := a.store.RestorePreview(name)
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply := struct {
		*conf.RestorePreview
		queueImpact
	}{RestorePreview: p}
	a.addQueueCount(&reply.queueImpact, p.Affected)
	writeJSON(w, reply)
}

// hasBackup reports whether name is one of the kept versions.
func (a *configAPI) hasBackup(name string) (bool, error) {
	bs, err := a.store.Backups()
	if err != nil {
		return false, err
	}
	for _, b := range bs {
		if b.Name == name {
			return true, nil
		}
	}
	return false, nil
}

type restoreReply struct {
	Digest          string               `json:"digest"`
	Affected        []conf.ChannelChange `json:"affected"`
	AggregatesReset []string             `json:"aggregates_reset"`
	queueCleared
}

// backupRestore puts a kept version back. Restoring backs the current set up
// first, so even a restore is undoable. When the version would change queued
// messages' targets, the body must carry confirm=true, and afterwards the
// queue hooks clear those queues.
func (a *configAPI) backupRestore(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req struct {
		Base    string `json:"base"`
		Confirm bool   `json:"confirm"`
	}
	if !a.readJSON(w, r, &req) {
		return
	}
	if req.Base == "" {
		a.fail(w, http.StatusBadRequest, "the request must carry base, the digest the configuration was read at")
		return
	}
	found, err := a.hasBackup(name)
	if err != nil {
		a.fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		a.fail(w, http.StatusNotFound, fmt.Sprintf("no backup %q", name))
		return
	}
	preview, err := a.store.RestorePreview(name)
	if err != nil {
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(preview.Affected) > 0 && !req.Confirm {
		a.needsConfirm(w, preview.Affected)
		return
	}
	affected, reset, err := a.store.RestoreWithImpact(name, req.Base)
	if err != nil {
		if errors.Is(err, conf.ErrConflict) {
			a.failConflict(w, err.Error())
			return
		}
		a.fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply := restoreReply{
		Digest:          a.store.Digest(),
		Affected:        affected,
		AggregatesReset: reset,
	}
	a.clearQueues(&reply.queueCleared, affected)
	writeJSON(w, reply)
}
