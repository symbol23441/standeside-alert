package channel

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"standeside-alert/internal/match"
)

// Expected values come from a separate implementation of the vendors' documented algorithms.
func TestAliyunSignature(t *testing.T) {
	q := url.Values{"Action": {"SingleCallByTts"}, "AccessKeyId": {"testid"}, "Timestamp": {"2026-01-01T00:00:00Z"},
		"SignatureNonce": {"n1"}, "TtsParam": {`{"src":"t 1*~"}`}, "CalledNumber": {"13800000000"}}
	want(t, aliyunSign("POST", q, "testsecret"), "Tr6r5Ij6/w0br+SBn4cTzPAyQeg=")
}

func TestTencentSignature(t *testing.T) {
	want(t, tc3Authorization("AKIDtest", "keytest", "vms", tencentVMSHost, "application/json; charset=utf-8", 1767225600, []byte(`{"a":1}`)),
		"TC3-HMAC-SHA256 Credential=AKIDtest/2026-01-01/vms/tc3_request, SignedHeaders=content-type;host, "+
			"Signature=9ceb5dc106f55187ac785584194d5892a8d3e399e50bb06e2a0efdee84bc2ca2")
}

func voiceEnv(extra Env) Env {
	env := Env{"ALERT_CHANNEL": "tencentvms", "ALERT_TENCENT_SECRET_ID": "id", "ALERT_TENCENT_SECRET_KEY": "k",
		"ALERT_TENCENT_VMS_APPID": "1", "ALERT_TENCENT_VMS_TEMPLATE_ID": "2", "ALERT_TENCENT_VMS_CALLED": "+8613800000000"}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

const vmsOK = `{"Response":{"SendStatus":{"CallId":"c"}}}`

func TestVoiceMatchPicksLines(t *testing.T) {
	c := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": "kind=command_failed|dispatch_failing, host=db1"}))
	for _, tc := range []struct {
		line  string
		calls int
	}{
		{`{"kind":"command_failed","host":"db1"}`, 1},
		{`{"kind":"dispatch_failing","host":"db1"}`, 1},
		{`{"kind":"command_failed","host":"web1"}`, 0},
		{`{"kind":"disk_full","host":"db1"}`, 0},
		{`{"host":"db1"}`, 0},
		{`not json`, 0},
	} {
		reqs := fake(t, 200, vmsOK)
		if err := c.Send(tc.line); err != nil {
			t.Fatal(err)
		}
		if len(*reqs) != tc.calls {
			t.Errorf("%s: %d calls, want %d", tc.line, len(*reqs), tc.calls)
		}
	}
}

// A legacy rule with nothing to match (`kind=`, `kind=|`, a bare `kind`) never
// matches, even when the field is present. It must not panic into a call.
func TestVoiceMatchEmptyAlternatives(t *testing.T) {
	for _, expr := range []string{"kind=", "kind=|", "kind"} {
		c := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": expr}))
		reqs := fake(t, 200, vmsOK)
		if err := c.Send(`{"kind":"command_failed"}`); err != nil {
			t.Fatal(err)
		}
		if len(*reqs) != 0 {
			t.Errorf("%s: %d calls, want 0", expr, len(*reqs))
		}
	}
}

func TestVoiceParams(t *testing.T) {
	reqs := fake(t, 200, vmsOK)
	c := mustGet(t, voiceEnv(Env{"ALERT_VOICE_PARAMS": "src, code=exit_code, missing, msg", "ALERT_VOICE_PARAM_MAX": "5"}))
	if err := c.Send(`{"src":"backup","exit_code":3,"msg":"第一行\n第二行很长很长"}`); err != nil {
		t.Fatal(err)
	}
	m := (*reqs)[0].json(t)
	for i, v := range []string{"backu", "3", "-", "第一行 第"} {
		want(t, dig(m, "TemplateParamSet", i), v)
	}
}

func TestVoiceInterval(t *testing.T) {
	dir := t.TempDir()
	c := mustGet(t, voiceEnv(Env{"ALERTS_FILE": filepath.Join(dir, "alerts.ndjson")}))

	fake(t, 500, "boom") // a failed call does not start the interval
	wantChannelError(t, c.Send(`{"kind":"a"}`))
	reqs := fake(t, 200, vmsOK)
	for i := 0; i < 3; i++ {
		if err := c.Send(`{"kind":"a"}`); err != nil {
			t.Fatal(err)
		}
	}
	if len(*reqs) != 1 {
		t.Fatalf("%d calls inside the interval, want 1", len(*reqs))
	}
	stamp := filepath.Join(dir, ".alert-voice-tencentvms")
	if _, err := os.Stat(stamp); err != nil {
		t.Fatal(err)
	}

	// --test calls regardless of the interval and does not move it
	before, _ := os.ReadFile(stamp)
	test := mustGet(t, voiceEnv(Env{"ALERTS_FILE": filepath.Join(dir, "alerts.ndjson"), "ALERT_TEST_SEND": "1", "ALERT_VOICE_MATCH": "kind=x"}))
	if err := test.Send(`{"kind":"test"}`); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 2 {
		t.Fatalf("test send did not call")
	}
	after, _ := os.ReadFile(stamp)
	want(t, string(after), string(before))

	// interval 0 disables it
	off := mustGet(t, voiceEnv(Env{"ALERTS_FILE": filepath.Join(dir, "alerts.ndjson"), "ALERT_VOICE_MIN_INTERVAL_SEC": "0"}))
	if err := off.Send(`{"kind":"a"}`); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 3 {
		t.Fatalf("interval 0 still blocked the call")
	}
}

// An expression containing `"` is the Alertmanager matcher syntax; anything else
// stays the old grammar. Both are decided by the same matcher.
func TestVoiceMatchNewSyntax(t *testing.T) {
	c := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": `kind="command_failed", host!="web1"`}))
	for _, tc := range []struct {
		line  string
		calls int
	}{
		{`{"kind":"command_failed","host":"db1"}`, 1},
		{`{"kind":"command_failed","host":"web1"}`, 0},
		{`{"kind":"disk_full","host":"db1"}`, 0},
		{`not json`, 0}, // no fields: a missing field is "", and "" != "command_failed"
	} {
		reqs := fake(t, 200, vmsOK)
		if err := c.Send(tc.line); err != nil {
			t.Fatal(err)
		}
		if len(*reqs) != tc.calls {
			t.Errorf("%s: %d calls, want %d", tc.line, len(*reqs), tc.calls)
		}
	}

	ops := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": `kind=~"command_.*", src!~"test"`}))
	for _, tc := range []struct {
		line  string
		calls int
	}{
		{`{"kind":"command_failed","src":"backup"}`, 1},
		{`{"kind":"command_failed","src":"test"}`, 0},
		{`{"kind":"disk_full","src":"backup"}`, 0},
	} {
		reqs := fake(t, 200, vmsOK)
		if err := ops.Send(tc.line); err != nil {
			t.Fatal(err)
		}
		if len(*reqs) != tc.calls {
			t.Errorf("%s: %d calls, want %d", tc.line, len(*reqs), tc.calls)
		}
	}
}

// Non-string values are compared as JSON text in both grammars. A bool matches
// "true", not the Go text "True"; a missing field matches nothing in the old
// grammar and only an empty value in the new one.
func TestVoiceMatchValueText(t *testing.T) {
	legacy := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": "ok=true|false, n=2"}))
	for _, tc := range []struct {
		line  string
		calls int
	}{
		{`{"ok":true,"n":2}`, 1},
		{`{"ok":false,"n":2}`, 1},
		{`{"ok":"true","n":2}`, 1},
		{`{"ok":true,"n":3}`, 0},
		{`{"ok":true}`, 0}, // n is missing, and a missing field never matches the old grammar
		{`{"n":2}`, 0},
	} {
		reqs := fake(t, 200, vmsOK)
		if err := legacy.Send(tc.line); err != nil {
			t.Fatal(err)
		}
		if len(*reqs) != tc.calls {
			t.Errorf("%s: %d calls, want %d", tc.line, len(*reqs), tc.calls)
		}
	}

	// The new syntax compares a missing field as "", so ok="" matches an alert
	// without ok, while ok="true" matches the JSON text of a bool.
	neu := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": `ok="", n!=""`}))
	reqs := fake(t, 200, vmsOK)
	if err := neu.Send(`{"n":2}`); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 1 {
		t.Fatalf("new syntax missing field: %d calls, want 1", len(*reqs))
	}
	present := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": `ok="true"`}))
	reqs = fake(t, 200, vmsOK)
	if err := present.Send(`{"ok":true}`); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 1 {
		t.Fatalf("new syntax bool: %d calls, want 1", len(*reqs))
	}
}

// An object value is HTML-escaped under the old grammar and left as written under
// the new one. The old grammar cannot hold the quotes of that JSON (a `"` selects
// the new syntax), so the two are compared here with the formatter each syntax uses.
func TestVoiceMatchObjectEscaping(t *testing.T) {
	var fields map[string]any
	if err := json.Unmarshal([]byte(`{"d":{"html":"<x>&"}}`), &fields); err != nil {
		t.Fatal(err)
	}
	legacy, err := match.ParseLegacy(`d={"html":"\u003cx\u003e\u0026"}`, fieldString)
	if err != nil {
		t.Fatal(err)
	}
	if !legacy.Match(fields) {
		t.Fatal("legacy formatter did not match the HTML-escaped object")
	}
	bare, err := match.ParseLegacy(`d={"html":"<x>&"}`, fieldString)
	if err != nil {
		t.Fatal(err)
	}
	if bare.Match(fields) {
		t.Fatal("legacy formatter matched the unescaped object text")
	}
	neu, err := match.Parse(`d="{\"html\":\"<x>&\"}"`)
	if err != nil {
		t.Fatal(err)
	}
	if !neu.Match(fields) {
		t.Fatal("new syntax did not match the unescaped object")
	}
}
func TestVoiceMatchSyntaxErrorAtGet(t *testing.T) {
	for _, expr := range []string{`kind="unterminated`, `a..b="c"`, `=x`} {
		_, err := Get(voiceEnv(Env{"ALERT_VOICE_MATCH": expr}))
		if err == nil {
			t.Errorf("Get accepted ALERT_VOICE_MATCH=%q", expr)
		}
	}
	if _, err := Get(voiceEnv(Env{"ALERT_VOICE_MATCH": `kind="ok"`})); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(voiceEnv(Env{"ALERT_VOICE_MATCH": "kind=ok"})); err != nil {
		t.Fatal(err)
	}
}

// A panic while matching is a matching error, and a matching error places the call.
func TestVoiceMatchPanicPlacesCall(t *testing.T) {
	c := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": `kind="ok"`}))
	voiceEval = func(match.Set, map[string]any) bool { panic("matcher broke") }
	t.Cleanup(func() { voiceEval = nil })
	reqs := fake(t, 200, vmsOK)
	if err := c.Send(`{"kind":"ok"}`); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 1 {
		t.Fatalf("panic while matching: %d calls, want 1", len(*reqs))
	}
}

// The documented convention: writers mark alerts that need a call with "phone_call": true.
func TestVoicePhoneCallConvention(t *testing.T) {
	c := mustGet(t, voiceEnv(Env{"ALERT_VOICE_MATCH": "phone_call=true"}))
	for line, calls := range map[string]int{
		`{"kind":"backup_failed","phone_call":true}`:   1,
		`{"kind":"backup_failed","phone_call":"true"}`: 1,
		`{"kind":"backup_failed","phone_call":false}`:  0,
		`{"kind":"backup_failed"}`:                     0,
	} {
		reqs := fake(t, 200, vmsOK)
		if err := c.Send(line); err != nil {
			t.Fatal(err)
		}
		if len(*reqs) != calls {
			t.Errorf("%s: %d calls, want %d", line, len(*reqs), calls)
		}
	}
}
