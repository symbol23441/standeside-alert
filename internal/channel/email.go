package channel

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"
)

// feishuSign is Feishu's webhook signature: HMAC-SHA256 keyed by "<ts>\n<secret>" over an empty message.
func feishuSign(ts, secret string) string {
	m := hmac.New(sha256.New, []byte(ts+"\n"+secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// Email sends one mail per line via SMTP. Subject is the line (truncated), body is the line.
type Email struct{ base }

func (c *Email) Send(text string) error {
	host, err := c.need("ALERT_SMTP_HOST")
	if err != nil {
		return err
	}
	rawTo, err := c.need("ALERT_EMAIL_TO")
	if err != nil {
		return err
	}
	var to []string
	for _, a := range strings.Split(rawTo, ",") {
		if a = strings.TrimSpace(a); a != "" {
			to = append(to, a)
		}
	}
	port := c.get("ALERT_SMTP_PORT", "587")
	if _, err := strconv.Atoi(port); err != nil {
		return errorf("email: bad ALERT_SMTP_PORT %q", port)
	}
	user := c.env["ALERT_SMTP_USER"]
	sender := c.get("ALERT_EMAIL_FROM", user)
	mode := strings.ToLower(c.get("ALERT_SMTP_TLS", "starttls")) // starttls | ssl | none
	prefix, ok := c.env["ALERT_EMAIL_SUBJECT_PREFIX"]
	if !ok {
		prefix = "[alert] "
	}

	msg := buildMessage(sender, to, strings.ReplaceAll(clip(prefix+text, 200), "\n", " "), text)
	if err := c.deliver(host, port, mode, user, c.env["ALERT_SMTP_PASSWORD"], sender, to, msg); err != nil {
		return errorf("email: %v", err)
	}
	return nil
}

func (c *Email) deliver(host, port, mode, user, password, sender string, to []string, msg []byte) error {
	timeout := c.timeout()
	addr := net.JoinHostPort(host, port)
	dialer := &net.Dialer{Timeout: timeout}
	var conn net.Conn
	var err error
	if mode == "ssl" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: host})
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return err
	}
	// One deadline for the whole session; a stuck server cannot hold the run past it.
	_ = conn.SetDeadline(time.Now().Add(3 * timeout))
	cl, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return err
	}
	defer cl.Close()
	if name, err := os.Hostname(); err == nil && name != "" {
		if err := cl.Hello(name); err != nil {
			return err
		}
	}
	if mode == "starttls" {
		if err := cl.StartTLS(&tls.Config{ServerName: host}); err != nil {
			return err
		}
	}
	if user != "" {
		if err := cl.Auth(pickAuth(cl, user, password)); err != nil {
			return err
		}
	}
	if err := cl.Mail(sender); err != nil {
		return err
	}
	for _, r := range to {
		if err := cl.Rcpt(r); err != nil {
			return err
		}
	}
	w, err := cl.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return cl.Quit()
}

func buildMessage(from string, to []string, subject, body string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(to, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
	qp := quotedprintable.NewWriter(&b)
	_, _ = qp.Write([]byte(body + "\r\n"))
	_ = qp.Close()
	return b.Bytes()
}

// pickAuth prefers PLAIN and falls back to LOGIN, whichever the server advertises.
// Unlike smtp.PlainAuth it does not refuse unencrypted connections: ALERT_SMTP_TLS=none
// is an explicit choice by whoever configured it.
func pickAuth(cl *smtp.Client, user, password string) smtp.Auth {
	_, mechs := cl.Extension("AUTH")
	for _, m := range strings.Fields(strings.ToUpper(mechs)) {
		if m == "PLAIN" {
			return plainAuth{user, password}
		}
	}
	if strings.Contains(strings.ToUpper(mechs), "LOGIN") {
		return &loginAuth{user: user, password: password}
	}
	return plainAuth{user, password}
}

type plainAuth struct{ user, password string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.password), nil
}

func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

type loginAuth struct {
	user, password string
	step           int
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.user), nil
	case 2:
		return []byte(a.password), nil
	}
	return nil, errors.New("unexpected server challenge")
}
