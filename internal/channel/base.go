package channel

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// base is embedded by every channel: its name plus config and HTTP helpers.
type base struct {
	env  Env
	name string
	id   int // instance id from ALERT_CHANNEL ("feishu:2"); 0 for a bare name
}

// Name is the channel's ALERT_CHANNEL entry: "feishu", or "feishu:2" for an instance.
func (b base) Name() string {
	if b.id > 0 {
		return b.name + ":" + strconv.Itoa(b.id)
	}
	return b.name
}

// InstanceID is the id after ':' in ALERT_CHANNEL, 0 for a bare name.
func (b base) InstanceID() int       { return b.id }
func (b *base) setInstanceID(id int) { b.id = id }

func (b base) need(key string) (string, error) {
	v := b.env[key]
	if v == "" {
		if b.id > 0 {
			key += "_" + strconv.Itoa(b.id)
		}
		return "", errorf("%s is required for channel %q", key, b.Name())
	}
	return v, nil
}

func (b base) get(key, def string) string {
	if v := b.env[key]; v != "" {
		return v
	}
	return def
}

// hookURL reads key and accepts either a full URL or only the token, which is appended to prefix.
func (b base) hookURL(key, prefix string) (string, error) {
	v, err := b.need(key)
	if err != nil || strings.HasPrefix(v, "http") {
		return v, err
	}
	return prefix + v, nil
}

func (b base) timeout() time.Duration {
	s, err := strconv.ParseFloat(b.get("ALERT_HTTP_TIMEOUT", "10"), 64)
	if err != nil || s <= 0 {
		s = 10
	}
	return time.Duration(s * float64(time.Second))
}

// transport is nil (http.DefaultTransport) except in tests, which point every host at a local server.
var transport http.RoundTripper

// post sends body and returns the decoded JSON object reply. hdr is key, value pairs.
// Non-2xx and transport errors are failures; a non-object reply comes back as {"_raw": ...}.
func (b base) post(url, contentType string, body []byte, hdr ...string) (map[string]any, error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, errorf("%s: %v", b.Name(), err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "alert-dispatch/"+Version)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := (&http.Client{Timeout: b.timeout(), Transport: transport}).Do(req)
	if err != nil {
		return nil, errorf("%s: %v", b.Name(), err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, errorf("%s: %v", b.Name(), err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, errorf("%s: HTTP %d: %s", b.Name(), resp.StatusCode, clip(string(data), 200))
	}
	r := map[string]any{}
	if len(bytes.TrimSpace(data)) == 0 {
		return r, nil
	}
	if json.Unmarshal(data, &r) != nil {
		return map[string]any{"_raw": clip(string(data), 200)}, nil
	}
	return r, nil
}

func (b base) postJSON(url string, payload any, hdr ...string) (map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, errorf("%s: %v", b.Name(), err)
	}
	return b.post(url, "application/json", data, hdr...)
}

func (b base) postForm(url string, form url.Values, hdr ...string) (map[string]any, error) {
	return b.post(url, "application/x-www-form-urlencoded", []byte(form.Encode()), hdr...)
}

// expect fails unless reply field key is present and equals want (a number, bool or string).
// A missing field is a failure too: these services always send it on success.
func (b base) expect(r map[string]any, key string, want any) error {
	if w, ok := want.(int); ok {
		want = float64(w) // JSON numbers decode as float64
	}
	if r[key] != want {
		return errorf("%s rejected: %v", b.Name(), r)
	}
	return nil
}

// clip keeps at most n runes.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// clipBytes keeps at most n bytes without splitting a rune.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// oneLine makes text fit a title: newlines become spaces, at most n runes.
func oneLine(text string, n int) string {
	return clip(strings.Join(strings.Fields(text), " "), n)
}
