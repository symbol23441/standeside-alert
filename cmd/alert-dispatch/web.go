package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"standeside-alert/internal/channel"
	"standeside-alert/internal/envfile"
	"standeside-alert/internal/postproc"
)

// defaultListen is where --web listens when no address is given.
const defaultListen = "127.0.0.1:8099"

// tokenHeader is the request header a non-loopback listen checks.
const tokenHeader = "X-Alert-Token"

//go:embed web
var webFS embed.FS

// checkListen reports an address that is not host:port. What the host is, loopback
// or not, is loopbackAddr's question: a non-loopback listen is allowed once a
// token is set.
func checkListen(addr string) error {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("address %q: %v", addr, err)
	}
	return nil
}

// loopbackAddr reports whether addr's host is "localhost" or a loopback IP.
// An empty host is the ":port" form, and that binds every interface, so it is
// not loopback: it needs a token. The unspecified addresses 0.0.0.0 and ::, and
// a hostname other than localhost, are not loopback either.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return loopbackName(host)
}

// loopbackName reports whether host is "localhost" or a loopback IP. An empty
// host is not: ":port" listens on every interface.
func loopbackName(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// authorizeListen decides how addr may be served. A loopback listen needs no
// token and logs nothing extra. Any other listen requires ALERT_WEB_TOKEN and
// says, on stderr, that channel secrets can be read through the page. The
// returned token is empty for a loopback listen.
func authorizeListen(addr string) (string, error) {
	if err := checkListen(addr); err != nil {
		return "", err
	}
	if loopbackAddr(addr) {
		return "", nil
	}
	token := os.Getenv("ALERT_WEB_TOKEN")
	if token == "" {
		return "", fmt.Errorf("ALERT_WEB_TOKEN is required to listen on %s", addr)
	}
	logf("listening on %s, not a loopback address: 渠道密钥可通过网页读取", addr)
	return token, nil
}

// templatesDir is the templates directory next to the rules file.
func templatesDir() string {
	return filepath.Join(filepath.Dir(cfg.rulesFile), "templates")
}

// loadWebRules is the rules the web server works with, in the zone loaded at
// start. A rules file that does not exist is no rules at all.
func loadWebRules() (*postproc.Rules, error) {
	return webRules(cfg.location)
}

// newWebHandler is the configuration page and its JSON API.
//
// token empty is a loopback listen: every request is checked against its Host,
// and no token is required. token set is any other listen: Host is not checked,
// GET / is served so the page can ask for the token, and every other request
// must carry it in X-Alert-Token.
func newWebHandler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handlePage)
	mux.HandleFunc("GET /api/templates", handleTemplateList)
	mux.HandleFunc("GET /api/templates/{name}", handleTemplateGet)
	mux.HandleFunc("PUT /api/templates/{name}", handleTemplatePut)
	mux.HandleFunc("DELETE /api/templates/{name}", handleTemplateDelete)
	mux.HandleFunc("GET /api/rules", handleRulesGet)
	mux.HandleFunc("PUT /api/rules", handleRulesPut)
	mux.HandleFunc("POST /api/preview", handlePreview)
	mux.HandleFunc("GET /api/channels", handleChannelsGet)
	mux.HandleFunc("PUT /api/channels", handleChannelsPut)
	mux.HandleFunc("POST /api/channels/{name}/test", handleChannelTest)
	mux.HandleFunc("POST /api/preview/send", handlePreviewSend)
	mux.HandleFunc("GET /api/settings", handleSettingsGet)
	mux.HandleFunc("PUT /api/settings", handleSettingsPut)
	mux.HandleFunc("GET /api/aggregates", handleAggregatesGet)
	mux.HandleFunc("PUT /api/aggregates", handleAggregatesPut)
	mux.HandleFunc("POST /api/aggregates/test", handleAggregatesTest)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			if !loopbackHost(r.Host) {
				http.Error(w, "this page is only served to localhost\n", http.StatusForbidden)
				return
			}
			mux.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			mux.ServeHTTP(w, r)
			return
		}
		if !tokenMatches(r.Header.Get(tokenHeader), token) {
			http.Error(w, "unauthorized\n", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// tokenMatches reports whether got is the expected token. The comparison takes
// the same time either way, and a different length is still a mismatch.
func tokenMatches(got, want string) bool {
	gb, wb := []byte(got), []byte(want)
	if len(gb) != len(wb) {
		// Compare want with itself so a short or long header is not faster.
		subtle.ConstantTimeCompare(wb, wb)
		return false
	}
	return subtle.ConstantTimeCompare(gb, wb) == 1
}

// loopbackHost reports whether the host part of a Host header is localhost or a
// loopback IP. A browser page on any other name is turned away, even when that
// name resolves to this machine.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// handlePreview answers with exactly what --preview would print for the alert
// line in the body, from the rules and templates on disk now.
func handlePreview(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	loc, err := webLocation()
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	rs, err := webRules(loc)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writePreview(w, previewOf(string(body), rs, cfg.maxMsgBytes))
}

// webLocation resolves ALERT_TZ for one request. It does not touch cfg, which
// the dispatcher and --preview own.
func webLocation() (*time.Location, error) {
	name := os.Getenv("ALERT_TZ")
	if name == "" {
		return nil, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("ALERT_TZ: %v", err)
	}
	return loc, nil
}

// webRules loads the rules file for one request. A file that does not exist is
// no rules and is not created; postproc.Load still rejects a missing file, so
// the dispatcher and --preview are unchanged.
func webRules(loc *time.Location) (*postproc.Rules, error) {
	if _, err := os.Stat(cfg.rulesFile); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	rs, err := postproc.Load(cfg.rulesFile, postproc.Options{Location: loc})
	if err != nil {
		return nil, fmt.Errorf("ALERT_RULES: %v", err)
	}
	return rs, nil
}

// handleRulesGet returns the rules file's entries. A file that does not exist
// is no rules, so the answer is an empty list and the file is not created.
func handleRulesGet(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(cfg.rulesFile)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, []postproc.RuleEntry{})
			return
		}
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	entries, err := postproc.Entries(data)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []postproc.RuleEntry{}
	}
	writeJSON(w, entries)
}

// handleRulesPut replaces the rules file with the ordered list in the body.
// The bytes are checked with the same code Load uses; a failure is a 400 and
// writes nothing. A list that checks out is written atomically.
func handleRulesPut(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	entries, err := postproc.Entries(body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	pretty, err := postproc.MarshalRules(entries)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	loc, err := webLocation()
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	if err := postproc.Check(pretty, templatesDir(), postproc.Options{Location: loc}); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	list, err := webChannelList()
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	ids, err := channelIDs(list)
	if err != nil {
		http.Error(w, "ALERT_CHANNEL: "+err.Error()+"\n", http.StatusBadRequest)
		return
	}
	for i, e := range entries {
		for _, id := range e.To {
			if !ids[id] {
				http.Error(w, fmt.Sprintf("rule %d sends to channel %d, which ALERT_CHANNEL does not list\n", i+1, id), http.StatusBadRequest)
				return
			}
		}
	}
	if err := writeAtomic(cfg.rulesFile, pretty); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

// templateName takes the name out of the request and refuses one that is not a
// plain file name, so nothing is ever read or written outside the templates dir.
func templateName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if !postproc.ValidTemplateName(name) {
		http.Error(w, "template name must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$\n", http.StatusBadRequest)
		return "", false
	}
	return name, true
}

func handleTemplateList(w http.ResponseWriter, r *http.Request) {
	entries, err := os.ReadDir(templatesDir())
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, []string{})
			return
		}
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !postproc.ValidTemplateName(e.Name()) {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if names == nil {
		names = []string{}
	}
	writeJSON(w, names)
}

func handleTemplateGet(w http.ResponseWriter, r *http.Request) {
	name, ok := templateName(w, r)
	if !ok {
		return
	}
	data, err := os.ReadFile(filepath.Join(templatesDir(), name))
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "no such template\n", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(data)
}

func handleTemplatePut(w http.ResponseWriter, r *http.Request) {
	name, ok := templateName(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	if err := postproc.CheckTemplate(string(body)); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	if err := writeTemplate(name, body); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func handleTemplateDelete(w http.ResponseWriter, r *http.Request) {
	name, ok := templateName(w, r)
	if !ok {
		return
	}
	rs, err := loadWebRules()
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	if ns := rs.Referencing(name); len(ns) > 0 {
		http.Error(w, fmt.Sprintf("template %s is used by rule %s\n", name, joinNums(ns)), http.StatusConflict)
		return
	}
	err = os.Remove(filepath.Join(templatesDir(), name))
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "no such template\n", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeTemplate puts body in the templates directory by writing a temp file
// beside it and renaming, so a reader never sees a half-written template. The
// directory is created only here, once the text has already been accepted.
func writeTemplate(name string, body []byte) error {
	dir := templatesDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, name), body)
}

// writeAtomic replaces path by writing a temp file in the same directory and
// renaming it. The directory must already exist: a rules file is only created
// once its bytes have been accepted, and never by a rejected save.
func writeAtomic(path string, body []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(body)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp)
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func joinNums(ns []int) string {
	var b strings.Builder
	for i, n := range ns {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%d", n)
	}
	return b.String()
}

// channelView is what GET /api/channels answers with: the picker groups, every
// channel's declared variables, and the values in the env file now.
type channelView struct {
	Channel  string          `json:"channel"`
	Groups   []channel.Group `json:"groups"`
	Channels []channelCard   `json:"channels"`
	// Values is every channel variable the file sets, instance names
	// (ALERT_FEISHU_WEBHOOK_2) included.
	Values map[string]string `json:"values"`
}

// channelCard is one channel and the variables its card shows.
type channelCard struct {
	Name string    `json:"name"`
	Vars []varView `json:"vars"`
}

// varView is one declared variable plus the value the file holds for it.
type varView struct {
	Name     string `json:"name"`
	Desc     string `json:"desc"`
	Required bool   `json:"required"`
	Secret   bool   `json:"secret"`
	Default  string `json:"default"`
	Shared   bool   `json:"shared"`
	Value    string `json:"value"`
}

// channelPut is the body of PUT /api/channels. Values holds only the keys the
// caller wants written; a key absent from it is left as it is.
type channelPut struct {
	Channel string            `json:"channel"`
	Values  map[string]string `json:"values"`
}

// handleChannelsGet returns the channel declarations and the current values.
// Without ALERT_ENV_FILE there is nothing to read, so the answer is 404 and the
// page hides the section.
func handleChannelsGet(w http.ResponseWriter, r *http.Request) {
	vals, ok := readChannelFile(w)
	if !ok {
		return
	}
	writeJSON(w, channelState(vals))
}

// handleChannelsPut writes channel and values into the env file. A key no
// channel declares, or a channel selection channel.Get rejects, is a 400 and
// the file is left untouched.
func handleChannelsPut(w http.ResponseWriter, r *http.Request) {
	path := channelFile(w)
	if path == "" {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	var put channelPut
	if err := json.Unmarshal(body, &put); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	if put.Values == nil {
		put.Values = map[string]string{}
	}
	allowed := declaredKeys()
	for key := range put.Values {
		if key == "ALERT_CHANNEL" || !channelKey(allowed, key) {
			http.Error(w, fmt.Sprintf("%s is not a channel variable\n", key), http.StatusBadRequest)
			return
		}
	}
	// The read, the check and the write are one critical section: two saves at
	// once would otherwise each read the old file and one would overwrite the other.
	channelMu.Lock()
	defer channelMu.Unlock()
	cur, ok := readChannelFile(w)
	if !ok {
		return
	}
	merged := map[string]string{}
	for k, v := range cur {
		merged[k] = v
	}
	for k, v := range put.Values {
		merged[k] = v
	}
	merged["ALERT_CHANNEL"] = put.Channel
	if err := checkChannel(merged); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	// A channel a rule sends to cannot go: the rule would name nothing.
	ids, _ := channelIDs(put.Channel) // checkChannel has parsed it
	loc, err := webLocation()
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	rs, err := webRules(loc)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	if miss := missingTarget(rs, ids); miss != "" {
		http.Error(w, miss+", which this channel list removes; change the rule first\n", http.StatusBadRequest)
		return
	}
	changes := map[string]string{"ALERT_CHANNEL": put.Channel}
	for k, v := range put.Values {
		changes[k] = v
	}
	if err := envfile.UpdateFile(path, changes); err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleChannelTest sends the --test line to the one channel named in the path.
// The channel is built from the process environment with the file's values over
// it, and the send touches no alerts file, cursor or retry queue.
func handleChannelTest(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if entries, err := channel.ParseEntries(name); err != nil || len(entries) != 1 || strings.Contains(name, ",") {
		http.Error(w, fmt.Sprintf("unknown channel %q\n", name), http.StatusNotFound)
		return
	}
	file, ok := readChannelFile(w)
	if !ok {
		return
	}
	env := channel.FromEnviron()
	for k, v := range file {
		env[k] = v
	}
	env["ALERT_CHANNEL"] = name
	err := sendTestEnv(env)
	reply := struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}{OK: err == nil}
	if err != nil {
		reply.Error = err.Error()
	}
	writeJSON(w, reply)
}

// sendResult is one channel's outcome of a preview send.
type sendResult struct {
	Channel string `json:"channel"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Skipped string `json:"skipped,omitempty"`
}

// handlePreviewSend sends the alert line in the body to every channel the env
// file enables, choosing each message as a run would: a filtered alert goes to
// none of them, a phone channel would get the alert JSON, and every other
// channel gets what the rules on disk make of it. Phone channels are skipped so
// a test never places a call; each has its own test button. No alerts file,
// cursor or retry queue is touched.
func handlePreviewSend(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	file, ok := readChannelFile(w)
	if !ok {
		return
	}
	loc, err := webLocation()
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	rs, err := webRules(loc)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusInternalServerError)
		return
	}
	env := channel.FromEnviron()
	for k, v := range file {
		env[k] = v
	}
	delete(env, "ALERT_TEST_SEND")
	list, err := channel.Get(env)
	if err != nil {
		http.Error(w, err.Error()+"\n", http.StatusBadRequest)
		return
	}
	if len(list) == 0 {
		http.Error(w, "还没有渠道，先在上方「渠道」区新增一个\n", http.StatusBadRequest)
		return
	}
	line := mark(strings.TrimRight(string(body), "\r\n"))
	text, filtered, res := previewMessage(line, rs, cfg.maxMsgBytes)
	reply := struct {
		Results []sendResult `json:"results"`
	}{Results: []sendResult{}}
	for _, c := range list {
		out := sendResult{Channel: c.Name()}
		switch {
		case filtered:
			out.Skipped = "已过滤，不发送"
		case channel.PlacesCalls(c):
			out.Skipped = "电话渠道不在这里测试，请用渠道列表里的“发测试消息”"
		case !receives(c, res.To):
			out.Skipped = "命中的规则不发到这个渠道"
		default:
			if err := c.Send(text); err != nil {
				out.Error = err.Error()
			} else {
				out.OK = true
			}
		}
		reply.Results = append(reply.Results, out)
	}
	writeJSON(w, reply)
}

// channelMu serialises a channel save's read-check-write of the env file.
// It guards that file only, not any per-request state.
var channelMu sync.Mutex

// channelFile is the path ALERT_ENV_FILE names, or "" after writing a 404.
func channelFile(w http.ResponseWriter) string {
	path := os.Getenv("ALERT_ENV_FILE")
	if path == "" {
		http.Error(w, "404 page not found\n", http.StatusNotFound)
		return ""
	}
	return path
}

// readChannelFile parses the env file. A missing file, or one that cannot be
// parsed, is reported and ok is false.
func readChannelFile(w http.ResponseWriter) (map[string]string, bool) {
	path := channelFile(w)
	if path == "" {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, fmt.Sprintf("ALERT_ENV_FILE: %v\n", err), http.StatusInternalServerError)
		return nil, false
	}
	defer f.Close()
	vals, err := envfile.Parse(f)
	if err != nil {
		http.Error(w, fmt.Sprintf("ALERT_ENV_FILE: %v\n", err), http.StatusInternalServerError)
		return nil, false
	}
	return vals, true
}

// channelState builds the GET answer from the values the file holds.
func channelState(vals map[string]string) channelView {
	view := channelView{Channel: vals["ALERT_CHANNEL"], Groups: channel.Groups, Values: map[string]string{}}
	allowed := declaredKeys()
	for k, v := range vals {
		if channelKey(allowed, k) {
			view.Values[k] = v
		}
	}
	for _, name := range channel.Names() {
		card := channelCard{Name: name}
		for _, v := range channel.Declarations(name) {
			if v.Internal {
				continue
			}
			card.Vars = append(card.Vars, varView{
				Name: v.Name, Desc: v.Desc, Required: v.Required, Secret: v.Secret,
				Default: v.Default, Shared: v.Shared, Value: vals[v.Name],
			})
		}
		view.Channels = append(view.Channels, card)
	}
	return view
}

// declaredKeys is every variable name some channel declares.
func declaredKeys() map[string]bool {
	keys := map[string]bool{}
	for _, name := range channel.Names() {
		for _, v := range channel.Declarations(name) {
			if v.Internal {
				continue
			}
			keys[v.Name] = true
		}
	}
	return keys
}

// channelKey reports whether key is a declared channel variable, either bare
// or with an instance suffix: ALERT_FEISHU_WEBHOOK or ALERT_FEISHU_WEBHOOK_2.
func channelKey(allowed map[string]bool, key string) bool {
	if allowed[key] {
		return true
	}
	i := strings.LastIndexByte(key, '_')
	if i < 0 || i == len(key)-1 {
		return false
	}
	for _, r := range key[i+1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return allowed[key[:i]]
}

// channelIDs is the instance ids an ALERT_CHANNEL value lists.
func channelIDs(list string) (map[int]bool, error) {
	entries, err := channel.ParseEntries(list)
	if err != nil {
		return nil, err
	}
	ids := map[int]bool{}
	for _, e := range entries {
		if e.ID > 0 {
			ids[e.ID] = true
		}
	}
	return ids, nil
}

// missingTarget names the first rule whose "to" lists an id ids lacks, or "".
func missingTarget(rs *postproc.Rules, ids map[int]bool) string {
	refs := rs.ChannelRefs()
	keys := make([]int, 0, len(refs))
	for id := range refs {
		keys = append(keys, id)
	}
	sort.Ints(keys)
	for _, id := range keys {
		if !ids[id] {
			return fmt.Sprintf("rule %d sends to channel %d", refs[id][0], id)
		}
	}
	return ""
}

// webChannelList is the ALERT_CHANNEL rules are checked against: the env file's
// when ALERT_ENV_FILE is set, the process environment's otherwise.
func webChannelList() (string, error) {
	path := os.Getenv("ALERT_ENV_FILE")
	if path == "" {
		return os.Getenv("ALERT_CHANNEL"), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("ALERT_ENV_FILE: %v", err)
	}
	defer f.Close()
	vals, err := envfile.Parse(f)
	if err != nil {
		return "", fmt.Errorf("ALERT_ENV_FILE: %v", err)
	}
	return vals["ALERT_CHANNEL"], nil
}

// checkChannel runs channel.Get against the environment a save would produce,
// so a bad channel name or a bad voice match is refused before anything is written.
func checkChannel(env map[string]string) error {
	e := channel.Env{}
	for k, v := range env {
		e[k] = v
	}
	_, err := channel.Get(e)
	return err
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

// serveWeb runs the configuration page until it is stopped. ALERT_RULES must be
// set; a missing rules file is treated as no rules and is not created.
// webAddr is the address this --web process listens on, for the page to show.
var webAddr string

func serveWeb(addr string) int {
	webAddr = addr
	if cfg.rulesFile == "" {
		logf("ALERT_RULES is not set")
		return 1
	}
	token, err := authorizeListen(addr)
	if err != nil {
		logf("%v", err)
		return 1
	}
	if err := loadTimezone(); err != nil {
		logf("%v", err)
		return 1
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logf("%v", err)
		return 1
	}
	srv := &http.Server{Handler: newWebHandler(token)}
	fmt.Printf("alert-dispatch: web on http://%s\n", ln.Addr())
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stopped
		signal.Stop(stopped)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		logf("%v", err)
		return 1
	}
	return 0
}
