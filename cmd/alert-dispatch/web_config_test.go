package main

// web_config_test.go exercises the Store-backed configuration API: the
// guards, the digest-conflict flow on every write, the reference checks, the
// channel test before a save, the ZIP export/import round trips with the
// queue-confirm flow, and the backup restore.
//
// Nothing here reaches a real server or places a call: the only channel a
// test sends through is the generic webhook pointed at a local httptest
// server, and the simulated aggregates run through the replay code in
// memory.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	conf "standeside-alert/internal/config"
)

// hookRecord is a QueueHooks pair that remembers what it was asked, for the
// tests to check the confirm flow actually reached the seam.
type hookRecord struct {
	mu          sync.Mutex
	countCalls  [][]int
	clearCalls  [][]int
	countResult int
	countErr    error
}

func (h *hookRecord) Count(ids []int) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.countCalls = append(h.countCalls, ids)
	if h.countErr != nil {
		return 0, h.countErr
	}
	return h.countResult, nil
}

func (h *hookRecord) Clear(ids []int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clearCalls = append(h.clearCalls, ids)
	return nil
}

func (h *hookRecord) counted() [][]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]int{}, h.countCalls...)
}

func (h *hookRecord) cleared() [][]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]int{}, h.clearCalls...)
}

// apiEnv is one handler over a fresh configuration directory.
type apiEnv struct {
	t     *testing.T
	dir   string
	store *conf.Store
	hooks *hookRecord
	h     http.Handler
}

func newAPI(t *testing.T) apiEnv {
	t.Helper()
	resetWeb(t)
	store, err := conf.Open(conf.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open config: %v", err)
	}
	hooks := &hookRecord{countResult: 7}
	h := NewConfigHandler(store, WithQueueHooks(QueueHooks{Count: hooks.Count, Clear: hooks.Clear}))
	return apiEnv{t: t, dir: store.Dir(), store: store, hooks: hooks, h: h}
}

// do issues one request as a loopback browser would.
func (e apiEnv) do(method, path, body string) *httptest.ResponseRecorder {
	return e.doHost(method, path, body, "127.0.0.1", nil)
}

func (e apiEnv) doHost(method, path, body, host string, hdr map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader io.Reader
	if body != "" || method == http.MethodPut || method == http.MethodPost || method == http.MethodDelete {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// upload POSTs a multipart form with the archive and extra fields, the shape
// the import endpoints take.
func (e apiEnv) upload(path string, archive []byte, fields map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if archive != nil {
		fw, err := mw.CreateFormFile("archive", "config.zip")
		if err != nil {
			e.t.Fatal(err)
		}
		fw.Write(archive)
	}
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		mw.WriteField(k, fields[k])
	}
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Host = "127.0.0.1"
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// decode parses a JSON answer body into v.
func (e apiEnv) decode(rec *httptest.ResponseRecorder, v any) {
	e.t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		e.t.Fatalf("body %s: %v", rec.Body, err)
	}
}

// digest asks GET /api/config for the current digest.
func (e apiEnv) digest() string {
	e.t.Helper()
	rec := e.do(http.MethodGet, "/api/config", "")
	if rec.Code != 200 {
		e.t.Fatalf("GET /api/config: %d %s", rec.Code, rec.Body)
	}
	var doc struct {
		Digest string `json:"digest"`
	}
	e.decode(rec, &doc)
	return doc.Digest
}

// seedChannel saves one channel instance through the API, the way the page
// would.
func (e apiEnv) seedChannel(name, typ, key, value string) string {
	e.t.Helper()
	body, err := json.Marshal(map[string]any{
		"base": e.digest(),
		"channels": []map[string]any{{
			"name": name, "type": typ,
			"config": map[string]string{key: value},
		}},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	rec := e.do(http.MethodPut, "/api/channels", string(body))
	if rec.Code != 200 {
		e.t.Fatalf("seed channel: %d %s", rec.Code, rec.Body)
	}
	return e.digest()
}

// seedTemplate saves a template through the API.
func (e apiEnv) seedTemplate(name, text string) string {
	e.t.Helper()
	rec := e.do(http.MethodPut, "/api/templates/"+name+"?base="+e.digest(), text)
	if rec.Code != 200 {
		e.t.Fatalf("seed template: %d %s", rec.Code, rec.Body)
	}
	return e.digest()
}

// seedRule saves one rule that renders through a template, after making sure
// the template exists.
func (e apiEnv) seedRule(template, when string, to []int) string {
	e.t.Helper()
	if template != "" && !strings.Contains(e.do(http.MethodGet, "/api/templates", "").Body.String(), template) {
		e.seedTemplate(template, "x ${kind}\n")
	}
	body, err := json.Marshal(map[string]any{
		"base":  e.digest(),
		"rules": []map[string]any{{"when": when, "action": "render", "template": template, "to": to}},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	rec := e.do(http.MethodPut, "/api/rules", string(body))
	if rec.Code != 200 {
		e.t.Fatalf("seed rule: %d %s", rec.Code, rec.Body)
	}
	return e.digest()
}

// exportArchive fetches an export ZIP from the API.
func (e apiEnv) exportArchive(t *testing.T, redacted bool) []byte {
	t.Helper()
	path := "/api/export/full"
	if redacted {
		path = "/api/export/redacted"
	}
	rec := e.do(http.MethodGet, path, "")
	if rec.Code != 200 {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "zip") {
		t.Errorf("content type %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("content disposition %q", cd)
	}
	return rec.Body.Bytes()
}

// zipText reads one entry of an archive the API produced. Entries are
// deflated, so tests must read them back, not search the archive bytes.
func zipText(t *testing.T, data []byte, name string) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			var buf bytes.Buffer
			buf.ReadFrom(rc)
			return buf.String()
		}
	}
	t.Fatalf("no entry %s", name)
	return ""
}

// settingsFile is settings.json on disk, for the tests that check what a
// save wrote.
func settingsFile(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The page and the match preview the API reuses: GET / serves the embedded
// HTML, and POST /api/preview answers exactly what --preview prints, from
// the store's rules and templates.
func TestConfigAPIPageAndPreview(t *testing.T) {
	e := newAPI(t)
	rec := e.do(http.MethodGet, "/", "")
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("GET /: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}

	// No rules: the alert goes out raw.
	rec = e.do(http.MethodPost, "/api/preview", `{"kind":"down","msg":"x"}`)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "action: raw") {
		t.Fatalf("preview = %q, want a raw answer", rec.Body.String())
	}

	// With a rule and a template, the rendered message is what the rules
	// make of it, named by the channel's numeric id.
	e.seedTemplate("t.tmpl", "告警 ${kind}\n")
	e.seedChannel("值班飞书", "feishu", "ALERT_FEISHU_WEBHOOK", "https://example.invalid/hook")
	e.seedRule("t.tmpl", `kind="down"`, []int{1})
	rec = e.do(http.MethodPost, "/api/preview", `{"kind":"down"}`)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "rule: 1") || !strings.Contains(out, "action: render") || !strings.Contains(out, "告警 down") {
		t.Errorf("preview = %q", out)
	}
	if !strings.Contains(out, "to: 1") {
		t.Errorf("preview omits the channel id: %q", out)
	}
}

// /api/info identifies what the page edits.
func TestConfigAPIInfo(t *testing.T) {
	e := newAPI(t)
	rec := e.do(http.MethodGet, "/api/info", "")
	if rec.Code != 200 {
		t.Fatalf("info: %d %s", rec.Code, rec.Body)
	}
	var doc struct {
		Host          string `json:"host"`
		ConfigDir     string `json:"config_dir"`
		Digest        string `json:"digest"`
		Version       string `json:"version"`
		TokenRequired bool   `json:"token_required"`
	}
	e.decode(rec, &doc)
	if doc.ConfigDir != e.dir || doc.Digest == "" || doc.Version != version || doc.TokenRequired {
		t.Errorf("info = %+v", doc)
	}
}

// The whole set in one answer, and the settings round trip with the digest
// conflict check.
func TestConfigAPIConfigAndSettings(t *testing.T) {
	e := newAPI(t)
	rec := e.do(http.MethodGet, "/api/config", "")
	if rec.Code != 200 {
		t.Fatalf("config: %d %s", rec.Code, rec.Body)
	}
	var doc struct {
		Digest   string            `json:"digest"`
		Settings map[string]string `json:"settings"`
		Rules    []json.RawMessage `json:"rules"`
		Groups   []json.RawMessage `json:"groups"`
	}
	e.decode(rec, &doc)
	if doc.Digest == "" || doc.Settings == nil || doc.Rules == nil || doc.Groups == nil {
		t.Errorf("config doc = %s", rec.Body)
	}

	// A settings save with the digest it read at.
	body := `{"base": "` + doc.Digest + `", "settings": {"tz": "Asia/Shanghai", "batch_max": 100}}`
	rec = e.do(http.MethodPut, "/api/settings", body)
	if rec.Code != 200 {
		t.Fatalf("settings put: %d %s", rec.Code, rec.Body)
	}
	onDisk := settingsFile(t, e.dir)
	if !strings.Contains(onDisk, "Asia/Shanghai") || !strings.Contains(onDisk, "100") {
		t.Errorf("settings.json = %q", onDisk)
	}

	// The value is what GET reports, the default shows for the rest.
	rec = e.do(http.MethodGet, "/api/settings", "")
	var sdoc struct {
		Digest string `json:"digest"`
		Items  []struct {
			Key     string `json:"key"`
			Value   string `json:"value"`
			Default string `json:"default"`
		} `json:"items"`
		Fixed []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"fixed"`
	}
	e.decode(rec, &sdoc)
	values := map[string]string{}
	for _, it := range sdoc.Items {
		values[it.Key] = it.Value
	}
	if values["tz"] != "Asia/Shanghai" || values["batch_max"] != "100" {
		t.Errorf("settings items = %v", values)
	}
	for _, it := range sdoc.Items {
		if it.Key == "retry_max" && (it.Value != "" || it.Default != "10") {
			t.Errorf("retry_max = %q default %q", it.Value, it.Default)
		}
	}
	foundFixed := false
	for _, f := range sdoc.Fixed {
		if f.Key == "alerts_file" && f.Value != "" {
			foundFixed = true
		}
	}
	if !foundFixed {
		t.Error("no alerts_file in the fixed settings")
	}

	// A stale digest is a conflict carrying the server's digest.
	body = `{"base": "` + doc.Digest + `", "settings": {"batch_max": 5}}`
	rec = e.do(http.MethodPut, "/api/settings", body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale settings put: %d %s", rec.Code, rec.Body)
	}
	var errBody struct {
		Error  string `json:"error"`
		Digest string `json:"digest"`
	}
	e.decode(rec, &errBody)
	if errBody.Digest == "" || errBody.Digest == doc.Digest {
		t.Errorf("conflict body = %s", rec.Body)
	}

	// A bad value is a 400 and writes nothing; so is a key the page does
	// not edit, and an unknown one.
	base := e.digest()
	for _, bad := range []string{
		`{"base": "` + base + `", "settings": {"batch_max": -1}}`,
		`{"base": "` + base + `", "settings": {"tz": "Mars/Olympus"}}`,
		`{"base": "` + base + `", "settings": {"alerts_file": "/tmp/x"}}`,
		`{"base": "` + base + `", "settings": {"nope": 1}}`,
		`{"base": "` + base + `", "settings": {"batch_max": 1.5}}`,
		`{"base": "", "settings": {"batch_max": 3}}`,
	} {
		rec = e.do(http.MethodPut, "/api/settings", bad)
		if rec.Code != 400 {
			t.Errorf("%s: %d %s, want 400", bad, rec.Code, rec.Body)
		}
	}

	// null clears a value again.
	body = `{"base": "` + e.digest() + `", "settings": {"tz": null}}`
	rec = e.do(http.MethodPut, "/api/settings", body)
	if rec.Code != 200 {
		t.Fatalf("clear tz: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(settingsFile(t, e.dir), "Asia/Shanghai") {
		t.Errorf("tz survived null: %q", settingsFile(t, e.dir))
	}
}

// Channels: add with id assignment, edit, disable, and the reference checks
// in both directions.
func TestConfigAPIChannels(t *testing.T) {
	e := newAPI(t)

	// New cards without an id get the next ids from the counter.
	body := `{"base": "` + e.digest() + `", "channels": [
		{"name": "值班飞书", "type": "feishu", "config": {"ALERT_FEISHU_WEBHOOK": "https://example.invalid/hook"}},
		{"name": "中转", "type": "webhook", "config": {"ALERT_WEBHOOK_URL": "https://example.invalid/relay"}}
	]}`
	rec := e.do(http.MethodPut, "/api/channels", body)
	if rec.Code != 200 {
		t.Fatalf("channels put: %d %s", rec.Code, rec.Body)
	}
	var doc struct {
		Digest   string `json:"digest"`
		NextID   int    `json:"next_id"`
		Channels []struct {
			ID      int    `json:"id"`
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"channels"`
	}
	e.decode(rec, &doc)
	if doc.NextID != 3 || len(doc.Channels) != 2 || doc.Channels[0].ID != 1 || doc.Channels[1].ID != 2 {
		t.Fatalf("channels doc = %s", rec.Body)
	}

	// GET shows the same, with the declarations the editor needs.
	rec = e.do(http.MethodGet, "/api/channels", "")
	var get struct {
		NextID   int `json:"next_id"`
		Channels []struct {
			ID      int      `json:"id"`
			Enabled bool     `json:"enabled"`
			Missing []string `json:"missing_required"`
		} `json:"channels"`
		Declarations map[string][]struct {
			Name     string `json:"name"`
			Required bool   `json:"required"`
			Secret   bool   `json:"secret"`
		} `json:"declarations"`
	}
	e.decode(rec, &get)
	if get.NextID != 3 || len(get.Channels) != 2 || get.Channels[0].ID != 1 || len(get.Channels[0].Missing) != 0 {
		t.Fatalf("channels get = %s", rec.Body)
	}
	if decls := get.Declarations["feishu"]; len(decls) == 0 || decls[0].Name != "ALERT_FEISHU_WEBHOOK" || !decls[0].Required || !decls[0].Secret {
		t.Errorf("feishu declarations = %s", rec.Body)
	}

	// A rule now references channel 2; dropping channel 2 from the list is
	// refused, naming the rule. Disabling it instead is allowed — pausing,
	// not removing.
	e.seedRule("t.tmpl", `kind="relay"`, []int{2})
	body = `{"base": "` + e.digest() + `", "channels": [
		{"id": 1, "name": "值班飞书", "type": "feishu", "config": {"ALERT_FEISHU_WEBHOOK": "https://example.invalid/hook"}}
	]}`
	rec = e.do(http.MethodPut, "/api/channels", body)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "rule 1") || !strings.Contains(rec.Body.String(), "#2") {
		t.Fatalf("drop referenced channel: %d %s", rec.Code, rec.Body)
	}
	body = `{"base": "` + e.digest() + `", "channels": [
		{"id": 1, "name": "值班飞书", "type": "feishu", "config": {"ALERT_FEISHU_WEBHOOK": "https://example.invalid/hook"}},
		{"id": 2, "name": "中转", "type": "webhook", "enabled": false, "config": {"ALERT_WEBHOOK_URL": "https://example.invalid/relay"}}
	]}`
	rec = e.do(http.MethodPut, "/api/channels", body)
	if rec.Code != 200 {
		t.Fatalf("disable channel: %d %s", rec.Code, rec.Body)
	}
	e.decode(rec, &doc)
	if doc.Channels[1].Enabled {
		t.Error("channel 2 should be disabled")
	}

	// A stale digest conflicts; a duplicate id, an unknown type, an unknown
	// config key and a missing base are 400s. The bodies keep channels 1
	// and 2, so the reference check is not what answers.
	keep := `[
		{"id": 1, "name": "值班飞书", "type": "feishu", "config": {"ALERT_FEISHU_WEBHOOK": "https://example.invalid/hook"}},
		{"id": 2, "name": "中转", "type": "webhook", "enabled": false, "config": {"ALERT_WEBHOOK_URL": "https://example.invalid/relay"}}`
	doc.Digest = e.digest()
	rec = e.do(http.MethodPut, "/api/channels", `{"base": "`+doc.Digest+`", "channels": `+keep+`,
		{"id": 1, "name": "a", "type": "webhook", "config": {}}
	]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "twice") {
		t.Errorf("duplicate id: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodPut, "/api/channels", `{"base": "`+e.digest()+`", "channels": `+keep+`,
		{"name": "x", "type": "no-such", "config": {}}
	]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "not a channel") {
		t.Errorf("unknown type: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodPut, "/api/channels", `{"base": "`+e.digest()+`", "channels": `+keep+`,
		{"name": "x", "type": "feishu", "config": {"NOT_A_VAR": "1"}}
	]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "NOT_A_VAR") {
		t.Errorf("unknown config key: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodPut, "/api/channels", `{"channels": []}`)
	if rec.Code != 400 {
		t.Errorf("missing base: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodPut, "/api/channels", `{"base": "stale-digest", "channels": `+keep+`]}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("stale digest: %d %s", rec.Code, rec.Body)
	}

	// Rules naming a channel the set does not have are refused by the
	// whole-set validation.
	rec = e.do(http.MethodPut, "/api/rules", `{"base": "`+e.digest()+`", "rules": [
		{"when": "kind=\"x\"", "action": "raw", "to": [99]}
	]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "99") {
		t.Errorf("rule to unknown channel: %d %s", rec.Code, rec.Body)
	}
}

// The test button: an unsaved form can be sent through before it is saved,
// and a saved instance by id. The only channel that actually goes somewhere
// is a webhook to a local httptest server — no real network, no disk change.
func TestConfigAPIChannelTestBeforeSave(t *testing.T) {
	e := newAPI(t)
	var got bytes.Buffer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Write(b)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	body := `{"type": "webhook", "config": {"ALERT_WEBHOOK_URL": "` + srv.URL + `"}}`
	rec := e.do(http.MethodPost, "/api/channels/test", body)
	if rec.Code != 200 {
		t.Fatalf("test: %d %s", rec.Code, rec.Body)
	}
	var reply struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	e.decode(rec, &reply)
	if !reply.OK || reply.Error != "" {
		t.Fatalf("test reply = %s", rec.Body)
	}
	if !strings.Contains(got.String(), "test message") {
		t.Errorf("the test send delivered %q", got.String())
	}

	// Nothing was saved.
	rec = e.do(http.MethodGet, "/api/channels", "")
	if !strings.Contains(rec.Body.String(), `"channels":[]`) {
		t.Errorf("the test saved a channel: %s", rec.Body)
	}

	// A saved instance by id.
	e.seedChannel("值班飞书", "webhook", "ALERT_WEBHOOK_URL", srv.URL)
	rec = e.do(http.MethodPost, "/api/channels/test", `{"id": 1}`)
	if rec.Code != 200 {
		t.Fatalf("test by id: %d %s", rec.Code, rec.Body)
	}
	e.decode(rec, &reply)
	if !reply.OK {
		t.Fatalf("test by id reply = %s", rec.Body)
	}

	// The failures the form can produce, each answered without saving.
	for _, c := range []struct {
		body string
		want string
		code int
	}{
		{`{"type": "webhook", "config": {}}`, "ALERT_WEBHOOK_URL", 200},
		{`{"type": "no-such", "config": {}}`, "not a channel", 400},
		{`{"type": "feishu", "config": {"NOT_A_VAR": "1"}}`, "NOT_A_VAR", 400},
		{`{"config": {}}`, "either id or type", 400},
		{`{"id": 42}`, "no channel #42", 404},
	} {
		rec = e.do(http.MethodPost, "/api/channels/test", c.body)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d %s, want %d with %q", c.body, rec.Code, rec.Body, c.code, c.want)
		}
	}
}

// Templates through the store: save, read raw, delete unreferenced, and a
// referenced delete refused with the rule numbers.
func TestConfigAPITemplates(t *testing.T) {
	e := newAPI(t)
	rec := e.do(http.MethodPut, "/api/templates/bad.tmpl?base="+e.digest(), "bad ${kind")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "unclosed") {
		t.Fatalf("bad template: %d %s", rec.Code, rec.Body)
	}
	d := e.seedTemplate("t.tmpl", "A ${kind}\n")
	rec = e.do(http.MethodGet, "/api/templates", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "t.tmpl") {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodGet, "/api/templates/t.tmpl", "")
	if rec.Code != 200 || rec.Body.String() != "A ${kind}\n" {
		t.Fatalf("get: %d %q", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodGet, "/api/templates/no-such.tmpl", "")
	if rec.Code != 404 {
		t.Fatalf("missing: %d", rec.Code)
	}

	// Unreferenced: the delete goes through.
	rec = e.do(http.MethodDelete, "/api/templates/t.tmpl?base="+d, "")
	if rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	// Referenced: refused, naming the rules.
	e.seedChannel("c", "webhook", "ALERT_WEBHOOK_URL", "https://example.invalid/x")
	e.seedRule("keep.tmpl", `kind="x"`, []int{1})
	rec = e.do(http.MethodDelete, "/api/templates/keep.tmpl?base="+e.digest(), "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "rule 1") {
		t.Fatalf("referenced delete: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodGet, "/api/templates", "")
	if !strings.Contains(rec.Body.String(), "keep.tmpl") {
		t.Errorf("the referenced template is gone: %s", rec.Body)
	}
	// Names the mux or the name check refuses never reach a save.
	for _, name := range []string{"../x", "a%2Fb", ".hidden"} {
		rec = e.do(http.MethodPut, "/api/templates/"+name+"?base="+e.digest(), "x ${n}")
		if rec.Code == 200 {
			t.Errorf("%s: %d, want a refusal", name, rec.Code)
		}
	}
}

// Aggregates through the store, plus the simulation: PUT validates, GET
// returns the stored array, and POST /api/aggregates/test answers with what
// --replay would print.
func TestConfigAPIAggregates(t *testing.T) {
	e := newAPI(t)
	rec := e.do(http.MethodPut, "/api/aggregates", `{"base": "`+e.digest()+`", "aggregates": "not json"}`)
	if rec.Code != 400 {
		t.Fatalf("bad aggregates: %d %s", rec.Code, rec.Body)
	}
	aggs := `[{"type": "window_burst", "name": "burst", "when": "kind=\"down\"", "window": "5m", "threshold": 2, "original": "drop"}]`
	rec = e.do(http.MethodPut, "/api/aggregates", `{"base": "`+e.digest()+`", "aggregates": `+aggs+`}`)
	if rec.Code != 200 {
		t.Fatalf("aggregates put: %d %s", rec.Code, rec.Body)
	}
	var doc struct {
		Digest     string          `json:"digest"`
		Aggregates json.RawMessage `json:"aggregates"`
	}
	e.decode(rec, &doc)
	if doc.Digest == "" {
		t.Errorf("put reply = %s", rec.Body)
	}
	rec = e.do(http.MethodGet, "/api/aggregates", "")
	if rec.Code != 200 {
		t.Fatalf("aggregates get: %d %s", rec.Code, rec.Body)
	}
	e.decode(rec, &doc)
	if !strings.Contains(string(doc.Aggregates), "burst") {
		t.Errorf("get = %s", rec.Body)
	}

	// The simulation: three matching lines inside the window, threshold 2 —
	// the third line is dropped by the rule and derives the burst alert.
	alerts := strings.Join([]string{
		`{"ts": "2026-01-01T00:00:00Z", "kind": "down", "msg": "1"}`,
		`{"ts": "2026-01-01T00:01:00Z", "kind": "down", "msg": "2"}`,
		`{"ts": "2026-01-01T00:02:00Z", "kind": "down", "msg": "3"}`,
	}, "\n")
	body, _ := json.Marshal(map[string]any{"rules": json.RawMessage(aggs), "alerts": alerts})
	rec = e.do(http.MethodPost, "/api/aggregates/test", string(body))
	if rec.Code != 200 {
		t.Fatalf("simulate: %d %s", rec.Code, rec.Body)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "derived by burst") || !strings.Contains(out, "dropped by burst") {
		t.Errorf("simulation = %q", out)
	}

	// Bad rules in the body are the replay's parse error.
	body, _ = json.Marshal(map[string]any{"rules": json.RawMessage(`[{"type":"nope"}]`), "alerts": ""})
	rec = e.do(http.MethodPost, "/api/aggregates/test", string(body))
	if rec.Code != 400 {
		t.Errorf("bad simulation rules: %d %s", rec.Code, rec.Body)
	}
}

// The access gate: loopback Host required without a token, Origin checked on
// mutating requests, token required when one is set.
func TestConfigAPIGuards(t *testing.T) {
	e := newAPI(t)

	// A Host that is not loopback is turned away; loopback names pass.
	if rec := e.doHost(http.MethodGet, "/api/info", "", "evil.example", nil); rec.Code != http.StatusForbidden {
		t.Errorf("foreign host: %d", rec.Code)
	}
	if rec := e.doHost(http.MethodGet, "/api/info", "", "localhost", nil); rec.Code != 200 {
		t.Errorf("localhost: %d", rec.Code)
	}
	if rec := e.doHost(http.MethodGet, "/api/info", "", "[::1]:8099", nil); rec.Code != 200 {
		t.Errorf("[::1]:8099: %d", rec.Code)
	}

	// A cross-site page may make this browser POST here; the Origin check
	// is what refuses it. Same-origin and no-origin pass.
	if rec := e.doHost(http.MethodPost, "/api/channels/test", `{}`, "127.0.0.1",
		map[string]string{"Origin": "http://evil.example"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST: %d %s", rec.Code, rec.Body)
	}
	if rec := e.doHost(http.MethodPost, "/api/channels/test", `{}`, "127.0.0.1",
		map[string]string{"Origin": "http://127.0.0.1"}); rec.Code == http.StatusForbidden {
		t.Errorf("same-origin POST refused: %d %s", rec.Code, rec.Body)
	}
	if rec := e.doHost(http.MethodPost, "/api/channels/test", `{}`, "127.0.0.1", nil); rec.Code == http.StatusForbidden {
		t.Errorf("originless POST refused: %d", rec.Code)
	}
	// Reads are not origin-checked: a cross-site page cannot read them
	// anyway, and the check is about state changes.
	if rec := e.doHost(http.MethodGet, "/api/info", "", "127.0.0.1",
		map[string]string{"Origin": "http://evil.example"}); rec.Code != 200 {
		t.Errorf("cross-origin GET: %d", rec.Code)
	}
	// An origin with no host ("null") matches nothing.
	if rec := e.doHost(http.MethodPost, "/api/channels/test", `{}`, "127.0.0.1",
		map[string]string{"Origin": "null"}); rec.Code != http.StatusForbidden {
		t.Errorf("origin null: %d", rec.Code)
	}

	// With a token, everything but GET / needs it in X-Alert-Token.
	t.Setenv("ALERT_WEB_TOKEN", "sekrit")
	if rec := e.doHost(http.MethodGet, "/", "", "127.0.0.1", nil); rec.Code != 200 {
		t.Errorf("GET / with token set: %d", rec.Code)
	}
	if rec := e.doHost(http.MethodGet, "/api/info", "", "127.0.0.1", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rec.Code)
	}
	if rec := e.doHost(http.MethodGet, "/api/info", "", "evil.example", map[string]string{"X-Alert-Token": "sekrit"}); rec.Code != 200 {
		t.Errorf("token but foreign host: %d", rec.Code)
	}
	rec := e.doHost(http.MethodGet, "/api/info", "", "127.0.0.1", map[string]string{"X-Alert-Token": "wrong"})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", rec.Code)
	}
	rec = e.doHost(http.MethodGet, "/api/info", "", "127.0.0.1", map[string]string{"X-Alert-Token": "sekrit"})
	if rec.Code != 200 {
		t.Errorf("right token: %d", rec.Code)
	}
	var doc struct {
		TokenRequired bool `json:"token_required"`
	}
	e.decode(rec, &doc)
	if !doc.TokenRequired {
		t.Error("info does not say a token is required")
	}
}

// Exports through the API: the full one carries the credentials, the
// redacted one does not.
func TestConfigAPIExports(t *testing.T) {
	e := newAPI(t)
	e.seedChannel("值班飞书", "feishu", "ALERT_FEISHU_WEBHOOK", "https://example.invalid/hook")
	next := e.store.Current().Clone()
	next.Channels[0].Config["ALERT_FEISHU_SECRET"] = "s3cret"
	if err := e.store.Save(next, e.store.Digest(), "add secret"); err != nil {
		t.Fatal(err)
	}

	full := e.exportArchive(t, false)
	if !strings.Contains(zipText(t, full, "channels.json"), "s3cret") {
		t.Error("full export lost the secret")
	}
	red := e.exportArchive(t, true)
	if strings.Contains(zipText(t, red, "channels.json"), "s3cret") {
		t.Error("redacted export leaked the secret")
	}
	if !strings.Contains(zipText(t, red, "channels.json"), "值班飞书") {
		t.Error("redacted export lost the channel")
	}
}

// The import flow through the API: preview, the confirm gate, the apply, and
// the queue seam on both sides.
func TestConfigAPIImport(t *testing.T) {
	src := newAPI(t)
	src.seedChannel("值班飞书", "feishu", "ALERT_FEISHU_WEBHOOK", "https://example.invalid/hook")
	src.seedRule("t.tmpl", `kind="x"`, []int{1})
	archive := src.exportArchive(t, false)

	dst := newAPI(t)

	// Preview against an empty set: counts, no impact, no queue count (the
	// hooks are only asked when something is affected).
	rec := dst.upload("/api/import/preview", archive, nil)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	var p struct {
		Channels int `json:"channels"`
		Rules    int `json:"rules"`
		Affected []struct {
			ID int `json:"id"`
		} `json:"affected"`
		QueueCount *int   `json:"queue_count"`
		QueueError string `json:"queue_error"`
	}
	dst.decode(rec, &p)
	if p.Channels != 1 || p.Rules != 1 || len(p.Affected) != 0 || p.QueueCount != nil {
		t.Fatalf("preview = %s", rec.Body)
	}

	// Now the target has a different channel #1: importing affects it.
	dst.seedChannel("别的", "webhook", "ALERT_WEBHOOK_URL", "https://example.invalid/other")
	rec = dst.upload("/api/import/preview", archive, nil)
	dst.decode(rec, &p)
	if len(p.Affected) != 1 || p.Affected[0].ID != 1 || p.QueueCount == nil || *p.QueueCount != 7 {
		t.Fatalf("preview with impact = %s (counted: %v)", rec.Body, dst.hooks.counted())
	}

	// Applying without confirm is refused with the affected list.
	rec = dst.upload("/api/import/apply", archive, map[string]string{"base": dst.digest()})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "confirm") {
		t.Fatalf("apply without confirm: %d %s", rec.Code, rec.Body)
	}

	// Applying with confirm replaces the set and clears the affected queue.
	rec = dst.upload("/api/import/apply", archive, map[string]string{"base": dst.digest(), "confirm": "1"})
	if rec.Code != 200 {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	var applied struct {
		Digest   string `json:"digest"`
		Affected []struct {
			ID int `json:"id"`
		} `json:"affected"`
		QueueCount *int `json:"queue_count"`
	}
	dst.decode(rec, &applied)
	if applied.Digest == "" || len(applied.Affected) != 1 || applied.QueueCount == nil || *applied.QueueCount != 1 {
		t.Fatalf("apply reply = %s", rec.Body)
	}
	if got := dst.hooks.cleared(); len(got) != 1 || len(got[0]) != 1 || got[0][0] != 1 {
		t.Fatalf("clear calls = %v", got)
	}
	rec = dst.do(http.MethodGet, "/api/channels", "")
	if !strings.Contains(rec.Body.String(), "值班飞书") || strings.Contains(rec.Body.String(), "别的") {
		t.Errorf("channels after import = %s", rec.Body)
	}

	// A stale base is a conflict; garbage and a missing archive are 400s.
	rec = dst.upload("/api/import/apply", archive, map[string]string{"base": "stale", "confirm": "true"})
	if rec.Code != http.StatusConflict {
		t.Errorf("stale apply: %d %s", rec.Code, rec.Body)
	}
	rec = dst.upload("/api/import/apply", []byte("not a zip"), map[string]string{"base": dst.digest()})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "not a readable ZIP") {
		t.Errorf("garbage apply: %d %s", rec.Code, rec.Body)
	}
	rec = dst.do(http.MethodPost, "/api/import/preview", "")
	if rec.Code != 400 {
		t.Errorf("no archive field: %d %s", rec.Code, rec.Body)
	}
}

// A sanitized import disables the channels whose credentials are gone.
func TestConfigAPIImportRedacted(t *testing.T) {
	src := newAPI(t)
	src.seedChannel("值班飞书", "feishu", "ALERT_FEISHU_WEBHOOK", "https://example.invalid/hook")
	archive := src.exportArchive(t, true)

	dst := newAPI(t)
	rec := dst.upload("/api/import/preview", archive, nil)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	var p struct {
		Redacted           bool `json:"redacted"`
		MissingCredentials []struct {
			ID      int      `json:"id"`
			Disable bool     `json:"disable"`
			Missing []string `json:"missing"`
		} `json:"missing_credentials"`
	}
	dst.decode(rec, &p)
	if !p.Redacted || len(p.MissingCredentials) != 1 || !p.MissingCredentials[0].Disable {
		t.Fatalf("preview = %s", rec.Body)
	}

	rec = dst.upload("/api/import/apply", archive, map[string]string{"base": dst.digest(), "confirm": "true"})
	if rec.Code != 200 {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	var channels struct {
		Channels []struct {
			ID      int  `json:"id"`
			Enabled bool `json:"enabled"`
		} `json:"channels"`
	}
	rec = dst.do(http.MethodGet, "/api/channels", "")
	dst.decode(rec, &channels)
	if len(channels.Channels) != 1 || channels.Channels[0].Enabled {
		t.Errorf("channels after sanitized import = %s", rec.Body)
	}
}

// Backups through the API: the list after a change, the restore preview with
// the queue count, the confirm gate, and the restore itself.
func TestConfigAPIBackups(t *testing.T) {
	e := newAPI(t)
	e.seedChannel("中转", "webhook", "ALERT_WEBHOOK_URL", "https://example.invalid/one")
	// A second save changes the channel: the first state becomes a version.
	body, _ := json.Marshal(map[string]any{
		"base": e.digest(),
		"channels": []map[string]any{{
			"id": 1, "name": "中转", "type": "webhook",
			"config": map[string]string{"ALERT_WEBHOOK_URL": "https://example.invalid/two"},
		}},
	})
	rec := e.do(http.MethodPut, "/api/channels", string(body))
	if rec.Code != 200 {
		t.Fatalf("second save: %d %s", rec.Code, rec.Body)
	}

	rec = e.do(http.MethodGet, "/api/backups", "")
	var list struct {
		Backups []struct {
			Name    string `json:"name"`
			Summary string `json:"summary"`
		} `json:"backups"`
	}
	e.decode(rec, &list)
	if len(list.Backups) == 0 || list.Backups[0].Summary == "" {
		t.Fatalf("backups = %s", rec.Body)
	}
	name := list.Backups[0].Name

	rec = e.do(http.MethodGet, "/api/backups/"+name, "")
	var preview struct {
		Name     string `json:"name"`
		Affected []struct {
			ID   int    `json:"id"`
			Kind string `json:"kind"`
		} `json:"affected"`
		QueueCount *int `json:"queue_count"`
	}
	e.decode(rec, &preview)
	if preview.Name != name || len(preview.Affected) != 1 || preview.Affected[0].ID != 1 || preview.QueueCount == nil || *preview.QueueCount != 7 {
		t.Fatalf("restore preview = %s", rec.Body)
	}

	// Restore without confirm is refused; with confirm it puts the old
	// target back and clears the affected queue.
	rec = e.do(http.MethodPost, "/api/backups/"+name+"/restore", `{"base": "`+e.digest()+`"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "confirm") {
		t.Fatalf("restore without confirm: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(http.MethodPost, "/api/backups/"+name+"/restore", `{"base": "`+e.digest()+`", "confirm": true}`)
	if rec.Code != 200 {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	var restored struct {
		Digest     string `json:"digest"`
		QueueCount *int   `json:"queue_count"`
	}
	e.decode(rec, &restored)
	if restored.Digest == "" || restored.QueueCount == nil || *restored.QueueCount != 1 {
		t.Fatalf("restore reply = %s", rec.Body)
	}
	if got := e.hooks.cleared(); len(got) == 0 || len(got[len(got)-1]) != 1 || got[len(got)-1][0] != 1 {
		t.Errorf("clear calls = %v", got)
	}
	rec = e.do(http.MethodGet, "/api/channels", "")
	if !strings.Contains(rec.Body.String(), "example.invalid/one") {
		t.Errorf("the restore did not put the old target back: %s", rec.Body)
	}

	// Unknown and malformed names are 404, never a read outside backups/.
	rec = e.do(http.MethodGet, "/api/backups/99990101T000000", "")
	if rec.Code != 404 {
		t.Errorf("unknown backup: %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/api/backups/99990101T000000/restore", `{"base": "`+e.digest()+`", "confirm": true}`)
	if rec.Code != 404 {
		t.Errorf("unknown backup restore: %d", rec.Code)
	}
}

// The whole point of the digest: a hand edit between a page's read and its
// write is a conflict, and a broken hand edit surfaces as reload_error while
// the last good set keeps serving.
func TestConfigAPIConflictAndReloadError(t *testing.T) {
	e := newAPI(t)
	e.seedChannel("中转", "webhook", "ALERT_WEBHOOK_URL", "https://example.invalid/x")
	before := e.digest()

	// A hand edit the store has not seen yet.
	if err := os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte("{\"tz\":\"Asia/Shanghai\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := `{"base": "` + before + `", "settings": {"batch_max": 9}}`
	rec := e.do(http.MethodPut, "/api/settings", body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("hand edit conflict: %d %s", rec.Code, rec.Body)
	}
	var errBody struct {
		Digest string `json:"digest"`
	}
	e.decode(rec, &errBody)
	if errBody.Digest == before {
		t.Errorf("conflict digest is the stale one: %s", rec.Body)
	}

	// A broken hand edit: reads keep answering from the last good set, with
	// reload_error saying what is wrong on disk.
	if err := os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec = e.do(http.MethodGet, "/api/config", "")
	var doc struct {
		Digest      string            `json:"digest"`
		ReloadError string            `json:"reload_error"`
		Channels    []json.RawMessage `json:"channels"`
	}
	e.decode(rec, &doc)
	if doc.ReloadError == "" || len(doc.Channels) != 1 {
		t.Errorf("config doc with a broken disk = %s", rec.Body)
	}

	// Fixing the files brings the reload_error down. A fresh struct, so a
	// field the answer omits does not keep the old value.
	if err := os.WriteFile(filepath.Join(e.dir, "settings.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var fixed struct {
		ReloadError string `json:"reload_error"`
	}
	e.decode(e.do(http.MethodGet, "/api/config", ""), &fixed)
	if fixed.ReloadError != "" {
		t.Errorf("reload_error after the fix = %q", fixed.ReloadError)
	}
}

// The hooks' own failure must not fail the preview: the count is optional.
// The import has to affect something for the hooks to be asked, so the
// channel's target changes after the archive was made.
func TestConfigAPIQueueHookError(t *testing.T) {
	e := newAPI(t)
	e.seedChannel("中转", "webhook", "ALERT_WEBHOOK_URL", "https://example.invalid/x")
	archive := e.exportArchive(t, false)
	next := e.store.Current().Clone()
	next.Channels[0].Config["ALERT_WEBHOOK_URL"] = "https://example.invalid/y"
	if err := e.store.Save(next, e.store.Digest(), "move"); err != nil {
		t.Fatal(err)
	}
	e.hooks.countErr = errors.New("state file locked")
	rec := e.upload("/api/import/preview", archive, nil)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	var p struct {
		Affected   []json.RawMessage `json:"affected"`
		QueueCount *int              `json:"queue_count"`
		QueueError string            `json:"queue_error"`
	}
	e.decode(rec, &p)
	if len(p.Affected) == 0 || p.QueueCount != nil || p.QueueError == "" {
		t.Errorf("preview = %s", rec.Body)
	}
}
