// Package channel holds the delivery channels for alert-dispatch (Strategy pattern).
//
//	ch, err := channel.Get(env)   // picks by ALERT_CHANNEL
//	err = ch.Send("one line of text")
//
// Every channel implements exactly one method, Send(text). The text is the raw
// alert line; a channel may wrap it in its own envelope but never alters it.
// Adding a channel = implement Channel, register its constructor in Registry.
package channel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Version is sent as the HTTP User-Agent; main overrides it at build time.
var Version = "dev"

// Env is the configuration a channel reads, normally the process environment.
type Env map[string]string

// FromEnviron returns the current process environment as an Env.
func FromEnviron() Env {
	env := Env{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// Error means delivery failed; the dispatcher will retry this line next run.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errorf(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

// Channel delivers one line of text as one message.
type Channel interface {
	Name() string
	// Send delivers text as one message and returns an *Error on failure.
	Send(text string) error
}

// Registry maps ALERT_CHANNEL values to constructors.
var Registry = map[string]func(Env) Channel{
	"file":     func(e Env) Channel { return &File{base{e, "file"}} },
	"feishu":   func(e Env) Channel { return &Feishu{base{e, "feishu"}} },
	"email":    func(e Env) Channel { return &Email{base{e, "email"}} },
	"dingtalk": func(e Env) Channel { return &Dingtalk{base{e, "dingtalk"}} },
	"telegram": func(e Env) Channel { return &Telegram{base{e, "telegram"}} },
	"webhook":  func(e Env) Channel { return &Webhook{base{e, "webhook"}} },
}

// Get returns the channel selected by ALERT_CHANNEL (default "file", case-insensitive).
func Get(env Env) (Channel, error) {
	name := strings.ToLower(env["ALERT_CHANNEL"])
	if name == "" {
		name = "file"
	}
	ctor, ok := Registry[name]
	if !ok {
		known := make([]string, 0, len(Registry))
		for k := range Registry {
			known = append(known, k)
		}
		sort.Strings(known)
		return nil, errorf("unknown ALERT_CHANNEL=%q; known: %v", name, known)
	}
	return ctor(env), nil
}

// ---------------------------------------------------------------- helpers shared by channels

type base struct {
	env  Env
	name string
}

func (b base) Name() string { return b.name }

func (b base) need(key string) (string, error) {
	v := b.env[key]
	if v == "" {
		return "", errorf("%s is required for channel %q", key, b.name)
	}
	return v, nil
}

func (b base) get(key, def string) string {
	if v := b.env[key]; v != "" {
		return v
	}
	return def
}

func (b base) timeout() time.Duration {
	s, err := strconv.ParseFloat(b.get("ALERT_HTTP_TIMEOUT", "10"), 64)
	if err != nil || s <= 0 {
		s = 10
	}
	return time.Duration(s * float64(time.Second))
}

// postJSON POSTs payload and returns the decoded JSON object reply.
// Non-2xx and transport errors are failures; a non-object reply comes back as {"_raw": ...}.
func (b base) postJSON(url string, payload any) (map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, errorf("%s: %v", b.name, err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, errorf("%s: %v", b.name, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "alert-dispatch/"+Version)
	resp, err := (&http.Client{Timeout: b.timeout()}).Do(req)
	if err != nil {
		return nil, errorf("%s: %v", b.name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, errorf("%s: %v", b.name, err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, errorf("%s: HTTP %d: %s", b.name, resp.StatusCode, clip(string(body), 200))
	}
	r := map[string]any{}
	if len(bytes.TrimSpace(body)) == 0 {
		return r, nil
	}
	if json.Unmarshal(body, &r) != nil {
		return map[string]any{"_raw": clip(string(body), 200)}, nil
	}
	return r, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// isZero reports whether a decoded JSON value is the number 0.
func isZero(v any) bool {
	f, ok := v.(float64)
	return ok && f == 0
}

// ---------------------------------------------------------------- channels

// File appends to a local log. Default when nothing is configured; used by tests.
type File struct{ base }

func (c *File) Send(text string) error {
	path := c.env["ALERT_SENT_LOG"]
	if path == "" {
		path = filepath.Join(filepath.Dir(c.env["ALERTS_FILE"]), "alerts-sent.log")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return errorf("file: %v", err)
	}
	_, err = f.WriteString(text + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return errorf("file: %v", err)
	}
	return nil
}

// Feishu posts to a Feishu group custom bot webhook, optionally signed.
type Feishu struct{ base }

const feishuBase = "https://open.feishu.cn/open-apis/bot/v2/hook/"

func (c *Feishu) Send(text string) error {
	url, err := c.need("ALERT_FEISHU_WEBHOOK")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(url, "http") {
		url = feishuBase + url
	}
	payload := map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
	if secret := c.env["ALERT_FEISHU_SECRET"]; secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		payload["timestamp"] = ts
		payload["sign"] = feishuSign(ts, secret)
	}
	r, err := c.postJSON(url, payload)
	if err != nil {
		return err
	}
	code, ok := r["code"]
	if !ok {
		code, ok = r["StatusCode"]
	}
	if ok && !isZero(code) {
		return errorf("feishu rejected: %v", r)
	}
	return nil
}

// Dingtalk posts to a DingTalk group bot webhook.
type Dingtalk struct{ base }

func (c *Dingtalk) Send(text string) error {
	url, err := c.need("ALERT_DINGTALK_WEBHOOK")
	if err != nil {
		return err
	}
	r, err := c.postJSON(url, map[string]any{"msgtype": "text", "text": map[string]string{"content": text}})
	if err != nil {
		return err
	}
	if code, ok := r["errcode"]; ok && !isZero(code) {
		return errorf("dingtalk rejected: %v", r)
	}
	return nil
}

// Telegram sends through the Bot API.
type Telegram struct{ base }

func (c *Telegram) Send(text string) error {
	token, err := c.need("ALERT_TELEGRAM_TOKEN")
	if err != nil {
		return err
	}
	chat, err := c.need("ALERT_TELEGRAM_CHAT_ID")
	if err != nil {
		return err
	}
	r, err := c.postJSON("https://api.telegram.org/bot"+token+"/sendMessage",
		map[string]any{"chat_id": chat, "text": text, "disable_web_page_preview": true})
	if err != nil {
		return err
	}
	if ok, _ := r["ok"].(bool); !ok {
		return errorf("telegram rejected: %v", r)
	}
	return nil
}

// Webhook POSTs {"text": line} to ALERT_WEBHOOK_URL; any 2xx is success.
type Webhook struct{ base }

func (c *Webhook) Send(text string) error {
	url, err := c.need("ALERT_WEBHOOK_URL")
	if err != nil {
		return err
	}
	_, err = c.postJSON(url, map[string]string{"text": text})
	return err
}
