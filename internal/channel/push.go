package channel

import (
	"net/url"
	"strconv"
	"strings"
)

// Phone push services: the line becomes a notification on a phone.
// Titles are the line itself flattened and clipped, since the line is all there is.

// Ntfy publishes to an ntfy topic (ntfy.sh or self-hosted). Body is the plain text.
type Ntfy struct{ base }

func (c *Ntfy) Send(text string) error {
	topic, err := c.need("ALERT_NTFY_TOPIC")
	if err != nil {
		return err
	}
	server := strings.TrimSuffix(c.get("ALERT_NTFY_SERVER", "https://ntfy.sh"), "/")
	var hdr []string
	if tok := c.env["ALERT_NTFY_TOKEN"]; tok != "" {
		hdr = append(hdr, "Authorization", "Bearer "+tok)
	}
	if p := c.env["ALERT_NTFY_PRIORITY"]; p != "" {
		hdr = append(hdr, "Priority", p)
	}
	_, err = c.post(server+"/"+url.PathEscape(topic), "text/plain; charset=utf-8", []byte(text), hdr...)
	return err
}

// Gotify posts to a self-hosted Gotify server with an application token.
type Gotify struct{ base }

func (c *Gotify) Send(text string) error {
	server, err := c.need("ALERT_GOTIFY_URL")
	if err != nil {
		return err
	}
	token, err := c.need("ALERT_GOTIFY_TOKEN")
	if err != nil {
		return err
	}
	msg := map[string]any{"title": oneLine(text, 100), "message": text}
	if p, err := strconv.Atoi(c.env["ALERT_GOTIFY_PRIORITY"]); err == nil {
		msg["priority"] = p
	}
	_, err = c.postJSON(strings.TrimSuffix(server, "/")+"/message", msg, "X-Gotify-Key", token)
	return err
}

// Bark pushes to an iPhone through a Bark server (api.day.app or self-hosted).
type Bark struct{ base }

func (c *Bark) Send(text string) error {
	key, err := c.need("ALERT_BARK_KEY")
	if err != nil {
		return err
	}
	server := strings.TrimSuffix(c.get("ALERT_BARK_SERVER", "https://api.day.app"), "/")
	r, err := c.postJSON(server+"/push", map[string]any{"device_key": key, "body": text, "group": "alert"})
	if err != nil {
		return err
	}
	return c.expect(r, "code", 200)
}
