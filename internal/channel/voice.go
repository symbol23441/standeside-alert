package channel

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"standeside-alert/internal/match"
)

// Phone calls: a text-to-speech call reads a pre-approved template aloud. Neither service
// can read arbitrary text, so the call fills the template's variables from fields of the
// alert line (ALERT_VOICE_PARAMS) instead of sending the line itself.
//
// A call costs money and wakes people up, so unlike the other channels these do not act on
// every line: ALERT_VOICE_MATCH picks the lines worth a call, and ALERT_VOICE_MIN_INTERVAL_SEC
// keeps calls apart. A line that is filtered out or falls inside the interval counts as
// delivered; the other channels still carry it.

// AliyunVoice places a call through Alibaba Cloud Voice Service (SingleCallByTts).
type AliyunVoice struct{ base }

// Validate reports a bad ALERT_VOICE_MATCH before any alert is read.
func (c *AliyunVoice) Validate() error { return c.base.validateVoice() }

// TencentVMS places a call through Tencent Cloud Voice Message Service (SendTtsVoice).
type TencentVMS struct{ base }

// Validate reports a bad ALERT_VOICE_MATCH before any alert is read.
func (c *TencentVMS) Validate() error { return c.base.validateVoice() }

func (c *AliyunVoice) Send(text string) error {
	id, err := c.need("ALERT_ALIYUN_ACCESS_KEY_ID")
	if err != nil {
		return err
	}
	secret, err := c.need("ALERT_ALIYUN_ACCESS_KEY_SECRET")
	if err != nil {
		return err
	}
	tts, err := c.need("ALERT_ALIYUN_VOICE_TTS_CODE")
	if err != nil {
		return err
	}
	called, err := c.need("ALERT_ALIYUN_VOICE_CALLED")
	if err != nil {
		return err
	}
	params, call, err := c.voiceGate(text)
	if !call || err != nil {
		return err
	}
	vars := map[string]string{}
	for _, p := range params {
		vars[p[0]] = p[1]
	}
	q := url.Values{
		"Action": {"SingleCallByTts"}, "Version": {"2017-05-25"}, "RegionId": {"cn-hangzhou"},
		"Format": {"JSON"}, "AccessKeyId": {id},
		"SignatureMethod": {"HMAC-SHA1"}, "SignatureVersion": {"1.0"}, "SignatureNonce": {nonce()},
		"Timestamp":    {time.Now().UTC().Format("2006-01-02T15:04:05Z")},
		"CalledNumber": {called}, "TtsCode": {tts},
		"PlayTimes": {c.get("ALERT_VOICE_PLAY_TIMES", "2")},
	}
	if len(vars) > 0 {
		b, _ := json.Marshal(vars)
		q.Set("TtsParam", string(b))
	}
	if show := c.env["ALERT_ALIYUN_VOICE_SHOW_NUMBER"]; show != "" {
		q.Set("CalledShowNumber", show)
	}
	q.Set("Signature", aliyunSign("POST", q, secret))
	r, err := c.postForm("https://dyvmsapi.aliyuncs.com/", q)
	if err != nil {
		return err
	}
	if err := c.expect(r, "Code", "OK"); err != nil {
		return err
	}
	c.voiceCalled()
	return nil
}

// aliyunSign is Alibaba Cloud's RPC signature (version 1.0): HMAC-SHA1 keyed by
// "<secret>&" over "<method>&%2F&<escaped canonical query>", Base64.
func aliyunSign(method string, q url.Values, secret string) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, len(keys))
	for i, k := range keys {
		pairs[i] = aliyunEscape(k) + "=" + aliyunEscape(q.Get(k))
	}
	m := hmac.New(sha1.New, []byte(secret+"&"))
	m.Write([]byte(method + "&" + aliyunEscape("/") + "&" + aliyunEscape(strings.Join(pairs, "&"))))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// aliyunEscape is RFC 3986 percent-encoding: space is %20, "~" is kept.
func aliyunEscape(s string) string {
	return strings.NewReplacer("+", "%20", "*", "%2A", "%7E", "~").Replace(url.QueryEscape(s))
}

const tencentVMSHost = "vms.tencentcloudapi.com"

func (c *TencentVMS) Send(text string) error {
	id, err := c.need("ALERT_TENCENT_SECRET_ID")
	if err != nil {
		return err
	}
	key, err := c.need("ALERT_TENCENT_SECRET_KEY")
	if err != nil {
		return err
	}
	app, err := c.need("ALERT_TENCENT_VMS_APPID")
	if err != nil {
		return err
	}
	tpl, err := c.need("ALERT_TENCENT_VMS_TEMPLATE_ID")
	if err != nil {
		return err
	}
	called, err := c.need("ALERT_TENCENT_VMS_CALLED")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(called, "+") {
		called = "+86" + called // the API wants E.164
	}
	playTimes, err := strconv.Atoi(c.get("ALERT_VOICE_PLAY_TIMES", "2"))
	if err != nil {
		return errorf("tencentvms: bad ALERT_VOICE_PLAY_TIMES: %v", err)
	}
	params, call, err := c.voiceGate(text)
	if !call || err != nil {
		return err
	}
	values := make([]string, len(params))
	for i, p := range params {
		values[i] = p[1]
	}
	body, _ := json.Marshal(map[string]any{
		"TemplateId": tpl, "TemplateParamSet": values, "CalledNumber": called,
		"VoiceSdkAppid": app, "PlayTimes": playTimes,
	})
	ts := time.Now().Unix()
	const ctype = "application/json; charset=utf-8"
	r, err := c.post("https://"+tencentVMSHost+"/", ctype, body,
		"Authorization", tc3Authorization(id, key, "vms", tencentVMSHost, ctype, ts, body),
		"X-TC-Action", "SendTtsVoice", "X-TC-Version", "2020-09-02",
		"X-TC-Timestamp", strconv.FormatInt(ts, 10),
		"X-TC-Region", c.get("ALERT_TENCENT_VMS_REGION", "ap-guangzhou"))
	if err != nil {
		return err
	}
	resp, _ := r["Response"].(map[string]any)
	if resp == nil || resp["Error"] != nil || resp["SendStatus"] == nil {
		return errorf("tencentvms rejected: %v", r)
	}
	c.voiceCalled()
	return nil
}

// tc3Authorization is Tencent Cloud's TC3-HMAC-SHA256 signature over a POST to "/"
// that signs the content-type and host headers.
func tc3Authorization(id, key, service, host, ctype string, ts int64, body []byte) string {
	date := time.Unix(ts, 0).UTC().Format("2006-01-02")
	hashHex := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	mac := func(k []byte, msg string) []byte {
		m := hmac.New(sha256.New, k)
		m.Write([]byte(msg))
		return m.Sum(nil)
	}

	canonical := "POST\n/\n\ncontent-type:" + ctype + "\nhost:" + host + "\n\ncontent-type;host\n" + hashHex(body)
	scope := date + "/" + service + "/tc3_request"
	toSign := "TC3-HMAC-SHA256\n" + strconv.FormatInt(ts, 10) + "\n" + scope + "\n" + hashHex([]byte(canonical))
	signing := mac(mac(mac([]byte("TC3"+key), date), service), "tc3_request")
	return "TC3-HMAC-SHA256 Credential=" + id + "/" + scope +
		", SignedHeaders=content-type;host, Signature=" + hex.EncodeToString(mac(signing, toSign))
}

// voiceGate decides whether text is worth a call, and returns the template variables
// as (name, value) pairs in ALERT_VOICE_PARAMS order. `alert-dispatch --test` sets
// ALERT_TEST_SEND=1, which skips the filter and the interval.
func (b base) voiceGate(text string) (params [][2]string, call bool, err error) {
	var fields map[string]any
	_ = json.Unmarshal([]byte(text), &fields) // a line that is not a JSON object has no fields
	test := b.env["ALERT_TEST_SEND"] == "1"
	if !test && !b.voiceMatches(fields) {
		return nil, false, nil
	}
	if !test {
		if wait := b.voiceWait(); wait > 0 {
			fmt.Fprintf(os.Stderr, "alert-dispatch: %s: no call, %ds left of ALERT_VOICE_MIN_INTERVAL_SEC\n", b.Name(), int(wait.Seconds()))
			return nil, false, nil
		}
	}
	limit, err := strconv.Atoi(b.get("ALERT_VOICE_PARAM_MAX", "20"))
	if err != nil || limit <= 0 {
		return nil, false, errorf("%s: bad ALERT_VOICE_PARAM_MAX %q", b.Name(), b.env["ALERT_VOICE_PARAM_MAX"])
	}
	for _, p := range strings.Split(b.env["ALERT_VOICE_PARAMS"], ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		name, field, ok := strings.Cut(p, "=")
		if !ok {
			field = name
		}
		v := fieldString(fields[strings.TrimSpace(field)])
		if v == "" {
			v = "-" // the services reject an empty variable
		}
		params = append(params, [2]string{strings.TrimSpace(name), oneLine(v, limit)})
	}
	return params, true, nil
}

// voiceMatchSet parses ALERT_VOICE_MATCH. Get calls it through Validate, so a bad
// expression fails the process before the cursor is read. An expression that
// contains a `"` is the Alertmanager syntax; anything else is the old grammar.
func (b base) voiceMatchSet() (match.Set, error) {
	expr := b.env["ALERT_VOICE_MATCH"]
	var (
		set match.Set
		err error
	)
	if strings.Contains(expr, `"`) {
		set, err = match.Parse(expr)
	} else {
		set, err = match.ParseLegacy(expr, fieldString)
	}
	if err != nil {
		return match.Set{}, errorf("%s: bad ALERT_VOICE_MATCH: %v", b.Name(), err)
	}
	return set, nil
}

func (b base) validateVoice() error {
	_, err := b.voiceMatchSet()
	return err
}

// voiceEval is match.Set.Match, except in the test that forces a matching panic.
var voiceEval func(match.Set, map[string]any) bool

// voiceMatches reports whether fields is worth a call. A panic while matching is
// a matching error, and a matching error places the call. A line that is not a
// JSON object is not an error: it has no fields, so every field is missing.
func (b base) voiceMatches(fields map[string]any) (call bool) {
	set, err := b.voiceMatchSet()
	if err != nil {
		return true
	}
	defer func() {
		if recover() != nil {
			call = true
		}
	}()
	if voiceEval != nil {
		return voiceEval(set, fields)
	}
	return set.Match(fields)
}

// fieldString renders a decoded JSON value for speech: strings as they are, others as JSON.
func fieldString(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// voiceStamp is the file that holds the time of this channel's last call, next to the
// alerts file. Without an alerts file (unit tests) there is no interval.
func (b base) voiceStamp() string {
	if b.env["ALERTS_FILE"] == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(b.env["ALERTS_FILE"]), ".alert-voice-"+strings.ReplaceAll(b.Name(), ":", "-"))
}

// voiceWait is how long until the next call is allowed; 0 or less means now.
func (b base) voiceWait() time.Duration {
	sec, err := strconv.Atoi(b.get("ALERT_VOICE_MIN_INTERVAL_SEC", "600"))
	if err != nil || sec <= 0 || b.voiceStamp() == "" {
		return 0
	}
	data, err := os.ReadFile(b.voiceStamp())
	if err != nil {
		return 0
	}
	last, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0
	}
	return time.Until(time.Unix(last, 0).Add(time.Duration(sec) * time.Second))
}

// voiceCalled records a successful call for the interval. A test call is not recorded.
// Failing to record does not fail the delivery: the call was placed.
func (b base) voiceCalled() {
	path := b.voiceStamp()
	if path == "" || b.env["ALERT_TEST_SEND"] == "1" {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(time.Now().Unix(), 10)+"\n"), 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func nonce() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36) + strconv.Itoa(os.Getpid())
}
