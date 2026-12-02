package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A channel section exists only when ALERT_ENV_FILE names a file. Without it
// the endpoints are not there, so a page that asks gets 404.
func TestChannelsNeedEnvFile(t *testing.T) {
	e := newWeb(t, `[]`)
	t.Setenv("ALERT_ENV_FILE", "")
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, "/api/channels"},
		{http.MethodPut, "/api/channels"},
		{http.MethodPost, "/api/channels/feishu/test"},
		{http.MethodPost, "/api/preview/send"},
	} {
		rec := e.do(t, call.method, call.path, "")
		if rec.Code != 404 {
			t.Errorf("%s %s = %d, want 404", call.method, call.path, rec.Code)
		}
	}
}

// GET /api/channels returns the groups, each channel's declarations and the
// current values, secrets included.
func TestChannelsGet(t *testing.T) {
	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	body := "# a comment\nALERT_CHANNEL=feishu\nALERT_FEISHU_WEBHOOK=https://example.test/hook\nALERT_FEISHU_SECRET=sekrit\n"
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)

	rec := e.do(t, http.MethodGet, "/api/channels", "")
	if rec.Code != 200 {
		t.Fatalf("GET: %d %q", rec.Code, rec.Body)
	}
	var got struct {
		Channel string `json:"channel"`
		Groups  []struct {
			Name     string   `json:"name"`
			Channels []string `json:"channels"`
		} `json:"groups"`
		Channels []struct {
			Name string `json:"name"`
			Vars []struct {
				Name     string `json:"name"`
				Desc     string `json:"desc"`
				Required bool   `json:"required"`
				Secret   bool   `json:"secret"`
				Default  string `json:"default"`
				Value    string `json:"value"`
			} `json:"vars"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body %s: %v", rec.Body, err)
	}
	if got.Channel != "feishu" {
		t.Fatalf("channel = %q, want feishu", got.Channel)
	}
	if len(got.Groups) == 0 || got.Groups[0].Name == "" {
		t.Fatalf("groups = %#v", got.Groups)
	}
	var feishu *struct {
		Name string `json:"name"`
		Vars []struct {
			Name     string `json:"name"`
			Desc     string `json:"desc"`
			Required bool   `json:"required"`
			Secret   bool   `json:"secret"`
			Default  string `json:"default"`
			Value    string `json:"value"`
		} `json:"vars"`
	}
	for i := range got.Channels {
		if got.Channels[i].Name == "feishu" {
			feishu = &got.Channels[i]
		}
	}
	if feishu == nil {
		t.Fatal("feishu missing from the answer")
	}
	seen := map[string]string{}
	for _, v := range feishu.Vars {
		seen[v.Name] = v.Value
		if v.Name == "ALERT_FEISHU_WEBHOOK" && !v.Required {
			t.Error("ALERT_FEISHU_WEBHOOK not required")
		}
		if v.Name == "ALERT_FEISHU_SECRET" && !v.Secret {
			t.Error("ALERT_FEISHU_SECRET not a secret")
		}
	}
	if seen["ALERT_FEISHU_WEBHOOK"] != "https://example.test/hook" || seen["ALERT_FEISHU_SECRET"] != "sekrit" {
		t.Fatalf("values = %#v", seen)
	}
}

// PUT writes only the declared keys and ALERT_CHANNEL, keeps comments and the
// file mode, and refuses a key no channel declares.
func TestChannelsPut(t *testing.T) {
	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	original := "# keep\nALERT_CHANNEL=file\nALERT_FILE=/var/log/alerts/alerts.ndjson\n"
	if err := os.WriteFile(path, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)

	body := `{"channel":"webhook","values":{"ALERT_WEBHOOK_URL":"http://127.0.0.1:1/hook"}}`
	rec := e.do(t, http.MethodPut, "/api/channels", body)
	if rec.Code != 204 {
		t.Fatalf("PUT: %d %q", rec.Code, rec.Body)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "# keep\n") || !strings.Contains(text, "ALERT_FILE=/var/log/alerts/alerts.ndjson\n") {
		t.Fatalf("comment or unrelated line lost:\n%s", text)
	}
	if !strings.Contains(text, "ALERT_CHANNEL=webhook\n") || !strings.Contains(text, "ALERT_WEBHOOK_URL=http://127.0.0.1:1/hook\n") {
		t.Fatalf("change not written:\n%s", text)
	}
	// A second save that changes nothing must not rewrite the file, and a save
	// that sets one new key must not blank the key written above.
	rec = e.do(t, http.MethodPut, "/api/channels", `{"channel":"webhook","values":{}}`)
	if rec.Code != 204 {
		t.Fatalf("resave: %d %q", rec.Code, rec.Body)
	}
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != text {
		t.Fatalf("an empty save changed the file:\n%s\nwas\n%s", again, text)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", fi.Mode().Perm())
	}

	bad := `{"channel":"webhook","values":{"ALERT_NOT_A_CHANNEL_VAR":"x"}}`
	rec = e.do(t, http.MethodPut, "/api/channels", bad)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "ALERT_NOT_A_CHANNEL_VAR") {
		t.Fatalf("undeclared: %d %q", rec.Code, rec.Body)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != text {
		t.Fatalf("a rejected key changed the file:\n%s", after)
	}
}

// A channel name channel.Get rejects is a 400 and writes nothing.
func TestChannelsPutBadChannel(t *testing.T) {
	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	original := "# keep\nALERT_CHANNEL=file\n"
	if err := os.WriteFile(path, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)

	rec := e.do(t, http.MethodPut, "/api/channels", `{"channel":"pigeon","values":{}}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "pigeon") {
		t.Fatalf("bad channel: %d %q", rec.Code, rec.Body)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("file changed:\n%s", got)
	}

	// A voice match channel.Get rejects fails the same way. The other voice
	// variables are valid, so only the match expression is what fails.
	rec = e.do(t, http.MethodPut, "/api/channels", `{"channel":"aliyunvoice","values":{"ALERT_VOICE_MATCH":"\"","ALERT_ALIYUN_ACCESS_KEY_ID":"id","ALERT_ALIYUN_ACCESS_KEY_SECRET":"sek","ALERT_ALIYUN_VOICE_TTS_CODE":"TTS_1","ALERT_ALIYUN_VOICE_CALLED":"13800000000"}}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "ALERT_VOICE_MATCH") {
		t.Fatalf("bad match: %d %q", rec.Code, rec.Body)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("file changed:\n%s", got)
	}
}

// POST /api/channels/{name}/test sends the --test line to that one channel,
// built from the process environment with the file's values over it.
func TestChannelsTestSend(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	body := "ALERT_CHANNEL=feishu\nALERT_WEBHOOK_URL=" + srv.URL + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)
	t.Setenv("ALERT_CHANNEL", "feishu")

	alerts := filepath.Join(e.dir, "alerts.ndjson")
	state := filepath.Join(e.dir, ".alert-dispatch.state")
	if err := os.WriteFile(alerts, []byte("{\"n\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := e.do(t, http.MethodPost, "/api/channels/webhook/test", "")
	if rec.Code != 200 {
		t.Fatalf("test: %d %q", rec.Code, rec.Body)
	}
	var reply struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("reply %s: %v", rec.Body, err)
	}
	if !reply.OK || reply.Error != "" {
		t.Fatalf("reply = %#v", reply)
	}
	var sent struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(got, &sent); err != nil {
		t.Fatalf("sent %s: %v", got, err)
	}
	if !strings.Contains(sent.Text, `"kind": "test"`) || !strings.Contains(sent.Text, "test message, please ignore") {
		t.Fatalf("sent %s, want the --test line", sent.Text)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("test send touched the state file: %v", err)
	}
	left, err := os.ReadFile(alerts)
	if err != nil {
		t.Fatal(err)
	}
	if string(left) != "{\"n\":1}\n" {
		t.Fatalf("alerts file changed: %q", left)
	}

	// The channel's own error comes back as text, not a 500.
	os.WriteFile(path, []byte("ALERT_CHANNEL=webhook\n"), 0o600)
	rec = e.do(t, http.MethodPost, "/api/channels/webhook/test", "")
	if rec.Code != 200 {
		t.Fatalf("failing test: %d %q", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.OK || !strings.Contains(reply.Error, "ALERT_WEBHOOK_URL") {
		t.Fatalf("failing reply = %#v", reply)
	}
}

// ALERT_TEST_SEND is read by the phone channels but only the test send sets it.
// A client must not be able to persist it: that would make every later run skip
// the voice match and the interval.
func TestChannelsPutRejectsInternal(t *testing.T) {
	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	original := "ALERT_CHANNEL=file\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)

	rec := e.do(t, http.MethodGet, "/api/channels", "")
	if rec.Code != 200 {
		t.Fatalf("GET: %d %q", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "ALERT_TEST_SEND") {
		t.Fatalf("GET lists ALERT_TEST_SEND:\n%s", rec.Body)
	}

	rec = e.do(t, http.MethodPut, "/api/channels", `{"channel":"file","values":{"ALERT_TEST_SEND":"1"}}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "ALERT_TEST_SEND") {
		t.Fatalf("PUT internal: %d %q, want 400 naming ALERT_TEST_SEND", rec.Code, rec.Body)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("file changed:\n%s", got)
	}
}

// The channel endpoints sit behind the same token gate as the rest.
func TestChannelsNeedToken(t *testing.T) {
	e := newWebToken(t, `[]`, "dummy-token")
	path := filepath.Join(e.dir, "alert.env")
	if err := os.WriteFile(path, []byte("ALERT_CHANNEL=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", path)

	rec := e.doToken(t, http.MethodGet, "/api/channels", "", "evil.example", "")
	if rec.Code != 401 {
		t.Fatalf("no token: %d, want 401", rec.Code)
	}
	rec = e.doToken(t, http.MethodGet, "/api/channels", "", "evil.example", "dummy-token")
	if rec.Code != 200 {
		t.Fatalf("right token: %d %q", rec.Code, rec.Body)
	}
}

// POST /api/preview/send sends the alert in the body to every enabled channel the
// way a real run would: people channels get what the rules make of it, the
// others the alert as written. Nothing else is touched.
func TestPreviewSend(t *testing.T) {
	bodies := map[string]string{}
	hook := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bodies[name] = string(b)
			io.WriteString(w, `{"ok":true}`)
		}))
	}
	slack, plain := hook("slack"), hook("webhook")
	defer slack.Close()
	defer plain.Close()

	e := newWeb(t, `[{"when":"kind=\"hb\"","action":"filter"},{"action":"render","template":"t.tmpl"}]`)
	os.MkdirAll(filepath.Join(e.dir, "templates"), 0o755)
	os.WriteFile(filepath.Join(e.dir, "templates", "t.tmpl"), []byte("ALERT ${kind}"), 0o644)
	path := filepath.Join(e.dir, "alert.env")
	env := "ALERT_CHANNEL=slack,webhook\nALERT_SLACK_WEBHOOK=" + slack.URL + "\nALERT_WEBHOOK_URL=" + plain.URL + "\n"
	os.WriteFile(path, []byte(env), 0o600)
	t.Setenv("ALERT_ENV_FILE", path)

	type result struct {
		Channel, Error, Skipped string
		OK                      bool
	}
	send := func(line string) map[string]result {
		t.Helper()
		rec := e.do(t, http.MethodPost, "/api/preview/send", line)
		if rec.Code != 200 {
			t.Fatalf("send: %d %q", rec.Code, rec.Body)
		}
		var reply struct{ Results []result }
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatalf("reply %s: %v", rec.Body, err)
		}
		out := map[string]result{}
		for _, r := range reply.Results {
			out[r.Channel] = r
		}
		return out
	}

	got := send(`{"kind":"disk"}`)
	if !got["slack"].OK || !got["webhook"].OK {
		t.Fatalf("results = %#v", got)
	}
	if !strings.Contains(bodies["slack"], "ALERT disk") {
		t.Fatalf("slack got %q, want the rendered message", bodies["slack"])
	}
	if !strings.Contains(bodies["webhook"], `\"kind\":\"disk\"`) && !strings.Contains(bodies["webhook"], `"kind":"disk"`) {
		t.Fatalf("webhook got %q, want the alert as written", bodies["webhook"])
	}

	delete(bodies, "slack")
	got = send(`{"kind":"hb"}`)
	if got["slack"].Skipped == "" || got["slack"].OK {
		t.Fatalf("filtered slack = %#v, want skipped", got["slack"])
	}
	if _, sent := bodies["slack"]; sent {
		t.Fatal("a filtered alert reached slack")
	}
	if !got["webhook"].OK {
		t.Fatalf("webhook = %#v", got["webhook"])
	}
}

// Instances: values come back under their suffixed names, a save accepts a
// declared name with an _<id> suffix, and the test button takes "type:id".
func TestChannelInstances(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	}))
	defer srv.Close()

	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	os.WriteFile(path, []byte("ALERT_CHANNEL=webhook:2\nALERT_WEBHOOK_URL_2="+srv.URL+"\n"), 0o600)
	t.Setenv("ALERT_ENV_FILE", path)
	t.Setenv("ALERT_CHANNEL", "")

	rec := e.do(t, http.MethodGet, "/api/channels", "")
	var view struct{ Values map[string]string }
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.Values["ALERT_WEBHOOK_URL_2"] != srv.URL {
		t.Fatalf("GET values %v (%v)", view.Values, err)
	}

	rec = e.do(t, http.MethodPut, "/api/channels", `{"channel":"webhook:2,feishu:5","values":{"ALERT_FEISHU_WEBHOOK_5":"tok"}}`)
	if rec.Code != 204 {
		t.Fatalf("PUT suffixed: %d %q", rec.Code, rec.Body)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "ALERT_FEISHU_WEBHOOK_5=tok") {
		t.Fatalf("file:\n%s", b)
	}
	rec = e.do(t, http.MethodPut, "/api/channels", `{"channel":"webhook:2","values":{"ALERT_NOPE_5":"x"}}`)
	if rec.Code != 400 {
		t.Fatalf("PUT undeclared suffixed: %d", rec.Code)
	}

	rec = e.do(t, http.MethodPost, "/api/channels/webhook:2/test", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":true`) || !strings.Contains(got, "test message") {
		t.Fatalf("test webhook:2: %d %q, server got %q", rec.Code, rec.Body, got)
	}
}

// A rule's "to" must name channels the env file lists, and a channel a rule
// names cannot be removed.
func TestRuleTargetsAndChannelRemoval(t *testing.T) {
	e := newWeb(t, `[]`)
	path := filepath.Join(e.dir, "alert.env")
	os.WriteFile(path, []byte("ALERT_CHANNEL=webhook:2\nALERT_WEBHOOK_URL_2=http://x.invalid\n"), 0o600)
	t.Setenv("ALERT_ENV_FILE", path)

	rec := e.do(t, http.MethodPut, "/api/rules", `[{"when":"","action":"raw","to":[7]}]`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "7") {
		t.Fatalf("rules to unknown id: %d %q", rec.Code, rec.Body)
	}
	rec = e.do(t, http.MethodPut, "/api/rules", `[{"when":"","action":"raw","to":[2]}]`)
	if rec.Code != 204 {
		t.Fatalf("rules to 2: %d %q", rec.Code, rec.Body)
	}
	rec = e.do(t, http.MethodPut, "/api/channels", `{"channel":"","values":{}}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "2") {
		t.Fatalf("removing a channel a rule uses: %d %q", rec.Code, rec.Body)
	}
}
