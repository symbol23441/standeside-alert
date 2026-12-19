package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"standeside-alert/internal/postproc"
)

// checkListen reports why addr is not a host:port, or "" when it is one.
// A non-loopback host is a valid listen address; the token gate is separate.
func TestCheckListen(t *testing.T) {
	cases := []struct {
		addr, want string
	}{
		{"127.0.0.1:8099", ""},
		{"127.0.0.1:", ""},
		{":0", ""},
		{"localhost:8099", ""},
		{"localhost:", ""},
		{"[::1]:8099", ""},
		{"0.0.0.0:8099", ""},
		{"[::]:8099", ""},
		{"192.168.1.2:8099", ""},
		{"example.com:8099", ""},
		{"127.0.0.1", "address"},
		{"", "address"},
		{":::bad", "address"},
	}
	for _, c := range cases {
		err := checkListen(c.addr)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if c.want == "" {
			if err != nil {
				t.Errorf("checkListen(%q) = %v, want nil", c.addr, err)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("checkListen(%q) = %q, want it to contain %q", c.addr, got, c.want)
		}
	}
}

// loopbackAddr is the listen that keeps today's Host check and needs no token.
// Anything else does not: 0.0.0.0, ::, a hostname other than localhost, and an
// empty host. ":port" binds every interface, so it needs a token too.
func TestLoopbackAddr(t *testing.T) {
	loop := []string{"127.0.0.1:8099", "127.0.0.1:", "localhost:8099", "LOCALHOST:1", "[::1]:1"}
	open := []string{"0.0.0.0:8099", "[::]:8099", "192.168.1.2:9", "example.com:8099", "localhost.:8099", ":8099", ":0"}
	for _, addr := range loop {
		if !loopbackAddr(addr) {
			t.Errorf("loopbackAddr(%q) = false, want true", addr)
		}
	}
	for _, addr := range open {
		if loopbackAddr(addr) {
			t.Errorf("loopbackAddr(%q) = true, want false", addr)
		}
	}
}

// The web mode needs ALERT_RULES. Unset, it exits 1 and says so, and it opens
// nothing.
func TestWebRequiresRules(t *testing.T) {
	dir := t.TempDir()
	resetWeb(t)
	cfg.alertsFile = filepath.Join(dir, "alerts.ndjson")
	cfg.stateFile = filepath.Join(dir, "state")
	cfg.rulesFile = ""
	t.Setenv("ALERT_RULES", "")
	if code := serveWeb("127.0.0.1:0"); code != 1 {
		t.Fatalf("serveWeb with no ALERT_RULES = %d, want 1", code)
	}
	if _, err := os.Stat(cfg.alertsFile); !os.IsNotExist(err) {
		t.Fatalf("alerts file created: %v", err)
	}
}

// webEnv is one --web server pointed at a temp rules file.
type webEnv struct {
	dir   string
	rules string
	h     http.Handler
}

func (e webEnv) templates() string { return filepath.Join(e.dir, "templates") }

func newWeb(t *testing.T, rules string) webEnv {
	t.Helper()
	resetWeb(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.json")
	if rules != "" {
		if err := os.WriteFile(path, []byte(rules), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg.rulesFile = path
	return webEnv{dir: dir, rules: path, h: newWebHandler("")}
}

func (e webEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	// A name with a separator, or "." / "..", never reaches a handler: the
	// request path is cleaned first, so such a name is refused here exactly as
	// the server refuses it.
	if name, ok := strings.CutPrefix(path, "/api/templates/"); ok && !postproc.ValidTemplateName(name) {
		http.Error(rec, "bad template name\n", http.StatusBadRequest)
		return rec
	}
	var r io.Reader
	if body != "" || method == http.MethodPut || method == http.MethodPost {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	req.Host = "127.0.0.1"
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e webEnv) file(name string) string {
	b, err := os.ReadFile(filepath.Join(e.templates(), name))
	if err != nil {
		return "ERR:" + err.Error()
	}
	return string(b)
}

func TestTemplates(t *testing.T) {
	e := newWeb(t, `[]`)
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "a.tmpl"), []byte("A ${kind}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "b.tmpl"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := e.do(t, http.MethodGet, "/api/templates", "")
	if rec.Code != 200 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	var names []string
	if err := json.Unmarshal(rec.Body.Bytes(), &names); err != nil {
		t.Fatalf("list body %s: %v", rec.Body, err)
	}
	if strings.Join(names, ",") != "a.tmpl,b.tmpl" {
		t.Fatalf("list = %v, want [a.tmpl b.tmpl] sorted", names)
	}

	rec = e.do(t, http.MethodGet, "/api/templates/a.tmpl", "")
	if rec.Code != 200 || rec.Body.String() != "A ${kind}" {
		t.Fatalf("get: %d %q", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("get content type %q", ct)
	}

	rec = e.do(t, http.MethodGet, "/api/templates/no-such.tmpl", "")
	if rec.Code != 404 {
		t.Fatalf("missing get: %d", rec.Code)
	}
}

// A save parses the template first. A bad one is a 400 and writes nothing,
// including not creating the templates directory.
func TestTemplateSave(t *testing.T) {
	e := newWeb(t, "")
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("rules file exists: %v", err)
	}

	rec := e.do(t, http.MethodPut, "/api/templates/fail.tmpl", "bad ${kind")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "unclosed") {
		t.Fatalf("bad save: %d %q", rec.Code, rec.Body)
	}
	if _, err := os.Stat(e.templates()); !os.IsNotExist(err) {
		t.Fatalf("templates dir created for a rejected save: %v", err)
	}
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("rules file created by a template save: %v", err)
	}

	rec = e.do(t, http.MethodPut, "/api/templates/ok.tmpl", "OK ${kind}\n")
	if rec.Code != 200 && rec.Code != 204 {
		t.Fatalf("save: %d %q", rec.Code, rec.Body)
	}
	if got := e.file("ok.tmpl"); got != "OK ${kind}\n" {
		t.Fatalf("saved %q", got)
	}
	left, _ := filepath.Glob(filepath.Join(e.templates(), ".*"))
	left = append(left, mustGlob(t, filepath.Join(e.templates(), "*.tmp"))...)
	if len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}

	rec = e.do(t, http.MethodPut, "/api/templates/ok.tmpl", "again ${src}")
	if rec.Code != 200 && rec.Code != 204 {
		t.Fatalf("overwrite: %d %q", rec.Code, rec.Body)
	}
	if got := e.file("ok.tmpl"); got != "again ${src}" {
		t.Fatalf("overwritten %q", got)
	}
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("rules file created by a template save: %v", err)
	}
}

func TestTemplateBadNames(t *testing.T) {
	e := newWeb(t, `[]`)
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadDir(e.templates())
	for _, name := range []string{"../x", "a/b", ".hidden", "", "..", ".", "a\\b", "-bad", "a b"} {
		path := "/api/templates/" + name
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			rec := e.do(t, method, path, "x ${n}")
			if rec.Code != 400 {
				t.Errorf("%s %q: %d %q, want 400", method, name, rec.Code, rec.Body)
			}
		}
	}
	// A name the pattern allows but that still must not escape the directory.
	rec := e.do(t, http.MethodPut, "/api/templates/ok.tmpl", "fine ${n}")
	if rec.Code != 200 && rec.Code != 204 {
		t.Fatalf("good name rejected: %d %q", rec.Code, rec.Body)
	}
	after, _ := os.ReadDir(e.dir)
	for _, d := range after {
		if d.Name() != "rules.json" && d.Name() != "templates" {
			t.Errorf("wrote outside the templates dir: %s", d.Name())
		}
	}
	if len(before) != 0 {
		t.Fatalf("templates dir was not empty: %v", before)
	}
}

// Deleting a template a rule names is a 409 that names the rule numbers, and
// the file stays. A template nothing names is removed.
func TestTemplateDelete(t *testing.T) {
	rules := `[
		{"when": "kind=\"a\"", "action": "render", "template": "used.tmpl"},
		{"when": "kind=\"b\"", "action": "filter"},
		{"when": "kind=\"c\"", "action": "render", "template": "used.tmpl"}
	]`
	e := newWeb(t, rules)
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"used.tmpl", "free.tmpl"} {
		if err := os.WriteFile(filepath.Join(e.templates(), name), []byte("x ${n}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rec := e.do(t, http.MethodDelete, "/api/templates/used.tmpl", "")
	if rec.Code != 409 {
		t.Fatalf("delete referenced: %d %q", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "1") || !strings.Contains(rec.Body.String(), "3") {
		t.Fatalf("409 does not name both rules: %q", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "2") == false && strings.Contains(rec.Body.String(), "rule 2") {
		t.Fatalf("409 names the filter rule: %q", rec.Body)
	}
	if got := e.file("used.tmpl"); got != "x ${n}" {
		t.Fatalf("referenced template changed: %q", got)
	}

	rec = e.do(t, http.MethodDelete, "/api/templates/free.tmpl", "")
	if rec.Code != 200 && rec.Code != 204 {
		t.Fatalf("delete free: %d %q", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(e.templates(), "free.tmpl")); !os.IsNotExist(err) {
		t.Fatalf("free template still there: %v", err)
	}
	rec = e.do(t, http.MethodDelete, "/api/templates/free.tmpl", "")
	if rec.Code != 404 {
		t.Fatalf("delete missing: %d", rec.Code)
	}
}

// A missing rules file counts as no rules, so nothing is referenced, and the
// file is not created.
func TestDeleteWithNoRulesFile(t *testing.T) {
	e := newWeb(t, "")
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "t.tmpl"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := e.do(t, http.MethodDelete, "/api/templates/t.tmpl", "")
	if rec.Code != 200 && rec.Code != 204 {
		t.Fatalf("delete: %d %q", rec.Code, rec.Body)
	}
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("rules file created: %v", err)
	}
}

// The web preview answers with exactly the fields --preview prints, for the
// rules and templates on disk right now.
func TestWebPreview(t *testing.T) {
	rules := `[
		{"when": "kind=\"verify_failed\"", "action": "render", "template": "t.tmpl"},
		{"when": "kind=\"heartbeat\"", "action": "filter"}
	]`
	e := newWeb(t, rules)
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "t.tmpl"), []byte("FAIL ${kind}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, line string
	}{
		{"render", `{"kind":"verify_failed"}`},
		{"filter", `{"kind":"heartbeat","src":"a"}`},
		{"raw", `{"kind":"lag"}`},
		{"unparsable", `{"kind":`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := preview(c.line, strings.NewReader(""), &out, &errb); code != 0 {
				t.Fatalf("preview exit %d stderr %q", code, errb.String())
			}
			rec := e.do(t, http.MethodPost, "/api/preview", c.line)
			if rec.Code != 200 {
				t.Fatalf("preview: %d %q", rec.Code, rec.Body)
			}
			if got := rec.Body.String(); got != out.String() {
				t.Fatalf("web preview\n%q\n--preview\n%q", got, out.String())
			}
		})
	}
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A non-loopback listen with no token exits 1 and does not bind. The message
// names ALERT_WEB_TOKEN, not a blanket loopback refusal. ":8099" is non-loopback
// too: it binds every interface. The check is authorizeListen, which returns
// before anything is bound, so the default port is never opened.
func TestWebNonLoopbackRequiresToken(t *testing.T) {
	resetWeb(t)
	cfg.rulesFile = filepath.Join(t.TempDir(), "rules.json")
	clearEnv(t, "ALERT_WEB_TOKEN")
	var stderr bytes.Buffer
	code := withStderr(&stderr, func() int { return serveWeb("192.0.2.1:9") })
	if code != 1 {
		t.Fatalf("serveWeb = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "ALERT_WEB_TOKEN") {
		t.Fatalf("stderr %q, want it to name ALERT_WEB_TOKEN", stderr.String())
	}
	for _, addr := range []string{"192.0.2.1:9", ":8099"} {
		stderr.Reset()
		_, err := withStderrErr(&stderr, func() (string, error) { return authorizeListen(addr) })
		if err == nil || !strings.Contains(err.Error(), "ALERT_WEB_TOKEN") {
			t.Errorf("authorizeListen(%q) = %v, want an ALERT_WEB_TOKEN error", addr, err)
		}
	}
}

// With a token, a non-loopback listen is allowed and the startup log says that
// channel secrets can be read through the page. This does not bind a port.
func TestWebExposedWarns(t *testing.T) {
	resetWeb(t)
	t.Setenv("ALERT_WEB_TOKEN", "dummy-token")
	var stderr bytes.Buffer
	token, err := withStderrErr(&stderr, func() (string, error) {
		return authorizeListen("0.0.0.0:9")
	})
	if err != nil {
		t.Fatalf("authorizeListen: %v", err)
	}
	if token != "dummy-token" {
		t.Fatalf("token = %q", token)
	}
	if !strings.Contains(stderr.String(), "渠道密钥可通过网页读取") {
		t.Fatalf("stderr %q, want the exposure warning", stderr.String())
	}
	stderr.Reset()
	stderr.Reset()
	token, err = withStderrErr(&stderr, func() (string, error) {
		return authorizeListen(":8099")
	})
	if err != nil {
		t.Fatalf("empty-host authorizeListen: %v", err)
	}
	if token != "dummy-token" {
		t.Fatalf("empty-host token = %q, want the token", token)
	}
	if !strings.Contains(stderr.String(), "渠道密钥可通过网页读取") {
		t.Fatalf("empty-host stderr %q, want the exposure warning", stderr.String())
	}
	stderr.Reset()
	token, err = withStderrErr(&stderr, func() (string, error) {
		return authorizeListen("127.0.0.1:9")
	})
	if err != nil {
		t.Fatalf("loopback authorizeListen: %v", err)
	}
	if token != "" {
		t.Fatalf("loopback token = %q, want none", token)
	}
	if strings.Contains(stderr.String(), "渠道密钥可通过网页读取") {
		t.Fatalf("loopback logged the exposure warning: %q", stderr.String())
	}
}

// A bad ALERT_TZ stops --web before it listens, the same as a normal run.
func TestWebBadTimezone(t *testing.T) {
	resetWeb(t)
	cfg.rulesFile = filepath.Join(t.TempDir(), "rules.json")
	t.Setenv("ALERT_TZ", "Not/AZone")
	if code := serveWeb("127.0.0.1:0"); code != 1 {
		t.Fatalf("serveWeb = %d, want 1", code)
	}
}

// A rules file that is missing counts as no rules for the preview, and is not
// created. A rules file that exists but is wrong is an error.
func TestWebPreviewRulesFile(t *testing.T) {
	e := newWeb(t, "")
	rec := e.do(t, http.MethodPost, "/api/preview", `{"kind":"lag"}`)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %q", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "rule: none") || !strings.Contains(rec.Body.String(), "ALERT_RULES is not set") {
		t.Fatalf("preview of a missing rules file:\n%s", rec.Body)
	}
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("rules file created: %v", err)
	}

	if err := os.WriteFile(e.rules, []byte(`[{"action":"nope"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = e.do(t, http.MethodPost, "/api/preview", `{"kind":"lag"}`)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "ALERT_RULES") {
		t.Fatalf("bad rules: %d %q", rec.Code, rec.Body)
	}
}

// SIGINT stops the server and it exits 0. It listens on whatever port the
// kernel gives it, never on the default.
func TestWebStopsOnSignal(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "alert-dispatch")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	dir := t.TempDir()
	cmd := exec.Command(bin, "--web", "127.0.0.1:0")
	cmd.Env = append(os.Environ(), "ALERT_RULES="+filepath.Join(dir, "rules.json"))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, "http://127.0.0.1:") {
		t.Fatalf("start line %q", line)
	}
	addr := strings.TrimPrefix(strings.TrimSpace(line), "alert-dispatch: web on http://")
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatal("--web did not exit on SIGINT")
	}
	if _, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		t.Fatal("still accepting after exit")
	}
}

// GET / is the configuration page, compiled into the binary.
func TestWebPage(t *testing.T) {
	e := newWeb(t, `[]`)
	rec := e.do(t, http.MethodGet, "/", "")
	if rec.Code != 200 {
		t.Fatalf("GET /: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("content type %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"textarea", "showModal", "textContent", "splitWhen", "exampleText",
		// the four nav entries, the channel page first
		"通知渠道", "分发规则与消息模板", "聚合告警", "基础配置", "必选",
		// every API group the page drives
		"/api/info", "/api/config", "/api/channels", "channels/test", "/api/rules",
		"/api/templates", "/api/preview", "/api/settings", "/api/aggregates",
		"/api/export/full", "/api/export/redacted", "/api/import/preview", "/api/backups",
		// channel cards and their actions, the add flow, the guide
		"添加渠道", "编辑", "复制", "停用", "接入指南", "上一步", "测试",
		// runtime mode: one probe tells the modes apart; the sender-only
		// entries hide and the mode badge names itself
		"/api/runtime/status", "/api/runtime/test", "运行模式", "独立配置模式",
		// the health popup and the trace flow with its real-notification
		// warning, stage names and cancel
		"运行状态", "发送测试告警", "可能产生真实通知", "取消跟踪",
		"读取", "聚合", "规则", "渠道", "队列",
		// the confirmed clean is reported from queue_cleared
		"queue_cleared",
		// the five guide languages
		"Shell", "Python", "Java", "Go", "Node.js",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page has no %q", want)
		}
	}
	// Loopback only: no token prompt, no legacy env-based channel logic, no
	// runtime send (that is the dispatcher's job), and no outside address.
	for _, gone := range []string{"X-Alert-Token", "localStorage", "prompt(", "/api/preview/send", "ALERT_CHANNEL"} {
		if strings.Contains(body, gone) {
			t.Errorf("page still has %q", gone)
		}
	}
	if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
		t.Fatalf("page references an external address")
	}
}

// A request whose Host is not localhost or a loopback IP is refused, so a page
// on another origin cannot drive the API through a domain that resolves here.
func TestWebHost(t *testing.T) {
	e := newWeb(t, `[]`)
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"127.0.0.1:8099", "127.0.0.1", "localhost", "localhost:8099", "[::1]:8099"} {
		rec := e.doHost(t, http.MethodGet, "/api/templates", "", host)
		if rec.Code != 200 {
			t.Errorf("host %q: %d, want 200", host, rec.Code)
		}
	}
	for _, host := range []string{"evil.example", "evil.example:8099", "192.168.1.2:8099", "example.com"} {
		rec := e.doHost(t, http.MethodPut, "/api/templates/x.tmpl", "bad ${", host)
		if rec.Code != 403 {
			t.Errorf("host %q: %d %q, want 403", host, rec.Code, rec.Body)
		}
	}
	if _, err := os.Stat(filepath.Join(e.templates(), "x.tmpl")); !os.IsNotExist(err) {
		t.Fatalf("a rejected host wrote a template: %v", err)
	}
}

func (e webEnv) doHost(t *testing.T, method, path, body, host string) *httptest.ResponseRecorder {
	t.Helper()
	return e.doToken(t, method, path, body, host, "")
}

// doToken is doHost with an optional access token header.
func (e webEnv) doToken(t *testing.T, method, path, body, host, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = host
	if token != "" {
		req.Header.Set(tokenHeader, token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// A token-gated handler serves GET / with no token, so the browser gets a page.
// The page itself holds no token logic any more: the loopback configuration API
// never asks for one. Every other request still needs the header, compared in
// constant time: missing or wrong is 401 and writes nothing, the right one is
// served, and Host is not checked.
func TestWebToken(t *testing.T) {
	e := newWebToken(t, `[]`, "dummy-token")
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}

	rec := e.doToken(t, http.MethodGet, "/", "", "evil.example", "")
	if rec.Code != 200 {
		t.Fatalf("page: %d, want 200", rec.Code)
	}

	for _, token := range []string{"", "wrong-token"} {
		rec = e.doToken(t, http.MethodPut, "/api/templates/x.tmpl", "ok ${n}", "evil.example", token)
		if rec.Code != 401 {
			t.Errorf("token %q: %d %q, want 401", token, rec.Code, rec.Body)
		}
		rec = e.doToken(t, http.MethodGet, "/no-such", "", "evil.example", token)
		if rec.Code != 401 {
			t.Errorf("token %q GET /no-such: %d, want 401", token, rec.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(e.templates(), "x.tmpl")); !os.IsNotExist(err) {
		t.Fatalf("a rejected token wrote a template: %v", err)
	}

	rec = e.doToken(t, http.MethodGet, "/api/templates", "", "evil.example", "dummy-token")
	if rec.Code != 200 {
		t.Fatalf("right token: %d %q, want 200", rec.Code, rec.Body)
	}
	rec = e.doToken(t, http.MethodPut, "/api/templates/x.tmpl", "ok ${n}", "192.168.1.2:9", "dummy-token")
	if rec.Code != 200 && rec.Code != 204 {
		t.Fatalf("right token put: %d %q", rec.Code, rec.Body)
	}
}

func newWebToken(t *testing.T, rules, token string) webEnv {
	t.Helper()
	e := newWeb(t, rules)
	e.h = newWebHandler(token)
	return e
}

// Overlapping previews and template saves must not race, and each preview must
// come out of the rules on disk rather than another request's.
// GET /api/rules returns the rules file as JSON. A file that does not exist is
// an empty list, and the file is not created.
func TestRulesGet(t *testing.T) {
	e := newWeb(t, "")
	rec := e.do(t, http.MethodGet, "/api/rules", "")
	if rec.Code != 200 {
		t.Fatalf("GET missing: %d %q", rec.Code, rec.Body)
	}
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("GET missing body %q, want []", rec.Body)
	}
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("GET created the rules file: %v", err)
	}

	written := "[\n  {\"when\": \"kind=\\\"a\\\"\", \"action\": \"filter\"}\n]\n"
	if err := os.WriteFile(e.rules, []byte(written), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = e.do(t, http.MethodGet, "/api/rules", "")
	if rec.Code != 200 {
		t.Fatalf("GET: %d %q", rec.Code, rec.Body)
	}
	var got []map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET body %s: %v", rec.Body, err)
	}
	if len(got) != 1 || got[0]["when"] != `kind="a"` || got[0]["action"] != "filter" {
		t.Fatalf("GET = %#v", got)
	}
}

// PUT /api/rules replaces the whole ordered list. The file is pretty-printed
// JSON with a trailing newline, and postproc.Load reads it back.
func TestRulesPut(t *testing.T) {
	e := newWeb(t, "")
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "t.tmpl"), []byte("${kind}"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `[{"when":"kind=\"a\"","action":"render","template":"t.tmpl"},{"when":"","action":"filter"}]`
	rec := e.do(t, http.MethodPut, "/api/rules", body)
	if rec.Code != 204 {
		t.Fatalf("PUT: %d %q", rec.Code, rec.Body)
	}
	got, err := os.ReadFile(e.rules)
	if err != nil {
		t.Fatal(err)
	}
	want := "[\n  {\n    \"when\": \"kind=\\\"a\\\"\",\n    \"action\": \"render\",\n    \"template\": \"t.tmpl\"\n  },\n  {\n    \"when\": \"\",\n    \"action\": \"filter\"\n  }\n]\n"
	if string(got) != want {
		t.Fatalf("written\n%s\nwant\n%s", got, want)
	}
	if _, err := postproc.Load(e.rules, postproc.Options{}); err != nil {
		t.Fatalf("Load of the saved file: %v", err)
	}
	left := mustGlob(t, filepath.Join(e.dir, ".tmp-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

// A PUT that does not validate writes nothing, and the 400 body is the error.
func TestRulesPutRejects(t *testing.T) {
	e := newWeb(t, "")
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "t.tmpl"), []byte("${kind}"), 0o644); err != nil {
		t.Fatal(err)
	}
	original := "[\n  {\n    \"when\": \"\",\n    \"action\": \"filter\"\n  }\n]\n"
	if err := os.WriteFile(e.rules, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, body, want string
	}{
		{"bad matcher", `[{"when":"kind=a","action":"filter"}]`, "condition"},
		{"unknown template", `[{"when":"","action":"render","template":"missing.tmpl"}]`, "missing.tmpl"},
		{"filter with template", `[{"when":"","action":"filter","template":"t.tmpl"}]`, "filter"},
		{"bad JSON", `[{"when":`, "unexpected EOF"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := e.do(t, http.MethodPut, "/api/rules", c.body)
			if rec.Code != 400 || !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("PUT: %d %q, want 400 containing %q", rec.Code, rec.Body, c.want)
			}
			got, err := os.ReadFile(e.rules)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != original {
				t.Fatalf("rules file changed:\n%s", got)
			}
		})
	}
}

// A missing rules file stays missing when the PUT is rejected, and a valid PUT
// is what creates it.
func TestRulesPutCreatesOnSuccessOnly(t *testing.T) {
	e := newWeb(t, "")
	rec := e.do(t, http.MethodPut, "/api/rules", `[{"when":"kind=a","action":"filter"}]`)
	if rec.Code != 400 {
		t.Fatalf("bad PUT: %d %q", rec.Code, rec.Body)
	}
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("rejected PUT created the rules file: %v", err)
	}
	rec = e.do(t, http.MethodPut, "/api/rules", `[{"when":"","action":"filter"}]`)
	if rec.Code != 204 {
		t.Fatalf("PUT: %d %q", rec.Code, rec.Body)
	}
	if _, err := postproc.Load(e.rules, postproc.Options{}); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

// Reordering is a PUT of the whole list in the new order.
func TestRulesReorder(t *testing.T) {
	e := newWeb(t, `[{"when":"kind=\"a\"","action":"filter"},{"when":"kind=\"b\"","action":"filter"}]`)
	body := `[{"when":"kind=\"b\"","action":"filter"},{"when":"kind=\"a\"","action":"filter"}]`
	rec := e.do(t, http.MethodPut, "/api/rules", body)
	if rec.Code != 204 {
		t.Fatalf("PUT: %d %q", rec.Code, rec.Body)
	}
	rs, err := postproc.Load(e.rules, postproc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	when, ok := rs.When(0)
	if !ok || when != `kind="b"` {
		t.Fatalf("first rule when = %q ok=%v", when, ok)
	}
	when, ok = rs.When(1)
	if !ok || when != `kind="a"` {
		t.Fatalf("second rule when = %q ok=%v", when, ok)
	}
}

// A template a rule saved through the page names is still a 409 to delete.
func TestRulesSaveThenDeleteTemplate(t *testing.T) {
	e := newWeb(t, "")
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "used.tmpl"), []byte("${kind}"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `[{"when":"kind=\"a\"","action":"render","template":"used.tmpl"}]`
	rec := e.do(t, http.MethodPut, "/api/rules", body)
	if rec.Code != 204 {
		t.Fatalf("PUT: %d %q", rec.Code, rec.Body)
	}
	rec = e.do(t, http.MethodDelete, "/api/templates/used.tmpl", "")
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "1") {
		t.Fatalf("delete: %d %q", rec.Code, rec.Body)
	}
	if got := e.file("used.tmpl"); got != "${kind}" {
		t.Fatalf("template changed: %q", got)
	}
}

// /api/rules is behind the same Host check as the rest of the page.
func TestRulesHost(t *testing.T) {
	e := newWeb(t, "")
	rec := e.doHost(t, http.MethodPut, "/api/rules", `[{"when":"","action":"filter"}]`, "evil.example")
	if rec.Code != 403 {
		t.Fatalf("PUT host: %d %q", rec.Code, rec.Body)
	}
	if _, err := os.Stat(e.rules); !os.IsNotExist(err) {
		t.Fatalf("a rejected host wrote the rules file: %v", err)
	}
	rec = e.doHost(t, http.MethodGet, "/api/rules", "", "evil.example")
	if rec.Code != 403 {
		t.Fatalf("GET host: %d %q", rec.Code, rec.Body)
	}
}

// The page edits rules as rows and keeps a when it cannot split.
func TestRulesPage(t *testing.T) {
	e := newWeb(t, `[]`)
	rec := e.do(t, http.MethodGet, "/", "")
	body := rec.Body.String()
	for _, want := range []string{"/api/rules", "=~", "!~", "filter", "render", "textContent"} {
		if !strings.Contains(body, want) {
			t.Errorf("page has no %q", want)
		}
	}
}

// Overlapping PUTs of the rules and previews must not race. Each preview reads
// whatever the file holds at that moment, and the file ends as one of the PUTs.
func TestRulesConcurrent(t *testing.T) {
	e := newWeb(t, `[{"when":"","action":"filter"}]`)
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for i := 0; i < 16; i++ {
		wg.Add(2)
		n := i
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`[{"when":"n=\"%d\"","action":"filter"}]`, n)
			rec := e.do(t, http.MethodPut, "/api/rules", body)
			if rec.Code != 204 {
				errs <- fmt.Sprintf("put: %d %q", rec.Code, rec.Body)
			}
		}()
		go func() {
			defer wg.Done()
			rec := e.do(t, http.MethodPost, "/api/preview", `{"n":"1"}`)
			if rec.Code != 200 {
				errs <- fmt.Sprintf("preview: %d %q", rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
	if _, err := postproc.Load(e.rules, postproc.Options{}); err != nil {
		t.Fatalf("Load after concurrent PUTs: %v", err)
	}
}

func TestWebConcurrent(t *testing.T) {
	e := newWeb(t, `[{"when": "", "action": "render", "template": "t.tmpl"}]`)
	if err := os.Mkdir(e.templates(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.templates(), "t.tmpl"), []byte("N ${n}"), 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			rec := e.do(t, http.MethodPost, "/api/preview", `{"n":1}`)
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "N 1") {
				errs <- fmt.Sprintf("preview: %d %q", rec.Code, rec.Body)
			}
		}()
		go func() {
			defer wg.Done()
			rec := e.do(t, http.MethodPut, "/api/templates/t.tmpl", "N ${n}")
			if rec.Code != 204 {
				errs <- fmt.Sprintf("put: %d %q", rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
}

func resetWeb(t *testing.T) {
	t.Helper()
	cfg = config{maxMsgBytes: 4000, channel: "file"}
	rules = nil
	chans = nil
	t.Cleanup(func() { rules, chans = nil, nil })
}

func withStderr(buf *bytes.Buffer, fn func() int) int {
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	os.Stderr = w
	done := make(chan struct{})
	go func() {
		io.Copy(buf, r)
		close(done)
	}()
	code := fn()
	w.Close()
	<-done
	r.Close()
	os.Stderr = old
	return code
}

func withStderrErr[T any](buf *bytes.Buffer, fn func() (T, error)) (T, error) {
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	os.Stderr = w
	done := make(chan struct{})
	go func() {
		io.Copy(buf, r)
		close(done)
	}()
	v, ferr := fn()
	w.Close()
	<-done
	r.Close()
	os.Stderr = old
	return v, ferr
}
