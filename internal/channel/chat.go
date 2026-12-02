package channel

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Group chat bots: each posts the line as a plain-text message to an incoming webhook.

// Feishu posts to a Feishu (or Lark) group custom bot webhook, optionally signed.
type Feishu struct{ base }

func (c *Feishu) Send(text string) error {
	hook, err := c.hookURL("ALERT_FEISHU_WEBHOOK", "https://open.feishu.cn/open-apis/bot/v2/hook/")
	if err != nil {
		return err
	}
	payload := map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
	if secret := c.env["ALERT_FEISHU_SECRET"]; secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		payload["timestamp"] = ts
		payload["sign"] = feishuSign(ts, secret)
	}
	r, err := c.postJSON(hook, payload)
	if err != nil {
		return err
	}
	code, ok := r["code"]
	if !ok {
		code, ok = r["StatusCode"]
	}
	if ok && code != float64(0) {
		return errorf("feishu rejected: %v", r)
	}
	return nil
}

// feishuSign is Feishu's webhook signature: HMAC-SHA256 keyed by "<ts>\n<secret>" over an empty message.
func feishuSign(ts, secret string) string {
	m := hmac.New(sha256.New, []byte(ts+"\n"+secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// Dingtalk posts to a DingTalk group bot webhook, optionally signed (加签).
type Dingtalk struct{ base }

func (c *Dingtalk) Send(text string) error {
	hook, err := c.hookURL("ALERT_DINGTALK_WEBHOOK", "https://oapi.dingtalk.com/robot/send?access_token=")
	if err != nil {
		return err
	}
	if secret := c.env["ALERT_DINGTALK_SECRET"]; secret != "" {
		ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
		sep := "&"
		if !strings.Contains(hook, "?") {
			sep = "?"
		}
		hook += sep + "timestamp=" + ts + "&sign=" + url.QueryEscape(dingtalkSign(ts, secret))
	}
	r, err := c.postJSON(hook, map[string]any{"msgtype": "text", "text": map[string]string{"content": text}})
	if err != nil {
		return err
	}
	return c.expect(r, "errcode", 0)
}

// dingtalkSign is DingTalk's webhook signature: HMAC-SHA256 keyed by secret over "<ts>\n<secret>".
func dingtalkSign(ts, secret string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "\n" + secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// Wecom posts to a WeCom (企业微信) group bot webhook. Text is limited to 2048 bytes.
type Wecom struct{ base }

func (c *Wecom) Send(text string) error {
	hook, err := c.hookURL("ALERT_WECOM_WEBHOOK", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=")
	if err != nil {
		return err
	}
	r, err := c.postJSON(hook, map[string]any{"msgtype": "text", "text": map[string]string{"content": clipBytes(text, 2048)}})
	if err != nil {
		return err
	}
	return c.expect(r, "errcode", 0)
}

// Slack posts to a Slack incoming webhook; Mattermost and Rocket.Chat accept the same payload.
type Slack struct{ base }

func (c *Slack) Send(text string) error {
	hook, err := c.need("ALERT_SLACK_WEBHOOK")
	if err != nil {
		return err
	}
	_, err = c.postJSON(hook, map[string]string{"text": text})
	return err
}

// Discord posts to a channel webhook. Content is limited to 2000 characters; mentions are disabled
// so an alert containing "@everyone" does not ping anyone.
type Discord struct{ base }

func (c *Discord) Send(text string) error {
	hook, err := c.need("ALERT_DISCORD_WEBHOOK")
	if err != nil {
		return err
	}
	_, err = c.postJSON(hook, map[string]any{
		"content":          clip(text, 2000),
		"allowed_mentions": map[string]any{"parse": []string{}},
	})
	return err
}

// Teams posts an Adaptive Card to a Teams Workflows webhook ("post to a channel when a
// webhook request is received"). The old Office 365 connector webhooks are retired.
type Teams struct{ base }

func (c *Teams) Send(text string) error {
	hook, err := c.need("ALERT_TEAMS_WEBHOOK")
	if err != nil {
		return err
	}
	card := map[string]any{
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":    "AdaptiveCard",
		"version": "1.4",
		"body":    []any{map[string]any{"type": "TextBlock", "text": text, "wrap": true}},
	}
	_, err = c.postJSON(hook, map[string]any{
		"type":        "message",
		"attachments": []any{map[string]any{"contentType": "application/vnd.microsoft.card.adaptive", "content": card}},
	})
	return err
}

// GoogleChat posts to a Google Chat space webhook.
type GoogleChat struct{ base }

func (c *GoogleChat) Send(text string) error {
	hook, err := c.need("ALERT_GOOGLECHAT_WEBHOOK")
	if err != nil {
		return err
	}
	_, err = c.postJSON(hook, map[string]string{"text": text})
	return err
}

// Telegram sends through the Bot API. Text is limited to 4096 characters.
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
	api := strings.TrimSuffix(c.get("ALERT_TELEGRAM_API", "https://api.telegram.org"), "/")
	r, err := c.postJSON(api+"/bot"+token+"/sendMessage",
		map[string]any{"chat_id": chat, "text": clip(text, 4096), "disable_web_page_preview": true})
	if err != nil {
		return err
	}
	return c.expect(r, "ok", true)
}
