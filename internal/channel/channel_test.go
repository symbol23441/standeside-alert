package channel

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func mustGet(t *testing.T, env Env) Channel {
	t.Helper()
	c, err := Get(env)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func wantChannelError(t *testing.T, err error) {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("want *channel.Error, got %v", err)
	}
}

// ---------------------------------------------------------------- registry

func TestDefaultIsFile(t *testing.T) {
	if _, ok := mustGet(t, Env{}).(*File); !ok {
		t.Fatal("default channel is not file")
	}
}

func TestSelectByNameCaseInsensitive(t *testing.T) {
	if _, ok := mustGet(t, Env{"ALERT_CHANNEL": "Feishu"}).(*Feishu); !ok {
		t.Fatal("Feishu")
	}
	if _, ok := mustGet(t, Env{"ALERT_CHANNEL": "email"}).(*Email); !ok {
		t.Fatal("email")
	}
}

func TestUnknownIsError(t *testing.T) {
	_, err := Get(Env{"ALERT_CHANNEL": "pigeon"})
	wantChannelError(t, err)
}

func TestRegisteredNamesMatch(t *testing.T) {
	for name, ctor := range Registry {
		if got := ctor(Env{}).Name(); got != name {
			t.Errorf("Registry[%q].Name() = %q", name, got)
		}
	}
}

func TestMissingConfigIsErrorNotPanic(t *testing.T) {
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "feishu"}).Send("x"))
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "email", "ALERT_SMTP_HOST": "h"}).Send("x"))
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "telegram", "ALERT_TELEGRAM_TOKEN": "t"}).Send("x"))
}

// ---------------------------------------------------------------- file

func TestFileAppendsLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sent.log")
	c := mustGet(t, Env{"ALERT_SENT_LOG": p})
	for _, s := range []string{"a", "b"} {
		if err := c.Send(s); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(p); string(got) != "a\nb\n" {
		t.Fatalf("got %q", got)
	}
}

// ---------------------------------------------------------------- http channels

// jsonServer replies with reply and records each request body.
func jsonServer(t *testing.T, status int, reply string) (*httptest.Server, *[]map[string]any) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &m)
		got = append(got, m)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestFeishuSignedPayload(t *testing.T) {
	srv, got := jsonServer(t, 200, `{"code":0}`)
	c := mustGet(t, Env{"ALERT_CHANNEL": "feishu", "ALERT_FEISHU_WEBHOOK": srv.URL, "ALERT_FEISHU_SECRET": "s"})
	if err := c.Send(`{"n":1}`); err != nil {
		t.Fatal(err)
	}
	m := (*got)[0]
	if m["msg_type"] != "text" || m["content"].(map[string]any)["text"] != `{"n":1}` {
		t.Fatalf("payload %v", m)
	}
	if m["sign"] != feishuSign(m["timestamp"].(string), "s") {
		t.Fatalf("bad sign %v", m)
	}
}

func TestFeishuRejected(t *testing.T) {
	srv, _ := jsonServer(t, 200, `{"code":19021,"msg":"sign match fail"}`)
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "feishu", "ALERT_FEISHU_WEBHOOK": srv.URL}).Send("x"))
}

func TestDingtalk(t *testing.T) {
	srv, got := jsonServer(t, 200, `{"errcode":0}`)
	if err := mustGet(t, Env{"ALERT_CHANNEL": "dingtalk", "ALERT_DINGTALK_WEBHOOK": srv.URL}).Send("x"); err != nil {
		t.Fatal(err)
	}
	if (*got)[0]["text"].(map[string]any)["content"] != "x" {
		t.Fatalf("payload %v", (*got)[0])
	}
	bad, _ := jsonServer(t, 200, `{"errcode":310000}`)
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "dingtalk", "ALERT_DINGTALK_WEBHOOK": bad.URL}).Send("x"))
}

func TestWebhookNon2xxIsError(t *testing.T) {
	ok, _ := jsonServer(t, 204, "")
	if err := mustGet(t, Env{"ALERT_CHANNEL": "webhook", "ALERT_WEBHOOK_URL": ok.URL}).Send("x"); err != nil {
		t.Fatal(err)
	}
	bad, _ := jsonServer(t, 500, "boom")
	wantChannelError(t, mustGet(t, Env{"ALERT_CHANNEL": "webhook", "ALERT_WEBHOOK_URL": bad.URL}).Send("x"))
}

// ---------------------------------------------------------------- email

// smtpServer is a minimal in-process SMTP server that records each DATA payload.
func smtpServer(t *testing.T) (port string, mails func() []string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var got []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				io.WriteString(conn, "220 test\r\n")
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					switch cmd := strings.ToUpper(strings.Fields(l + " x")[0]); cmd {
					case "EHLO", "HELO":
						io.WriteString(conn, "250-test\r\n250 OK\r\n")
					case "DATA":
						io.WriteString(conn, "354 go\r\n")
						var mail strings.Builder
						for {
							dl, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if dl == ".\r\n" {
								break
							}
							mail.WriteString(dl)
						}
						mu.Lock()
						got = append(got, mail.String())
						mu.Unlock()
						io.WriteString(conn, "250 ok\r\n")
					case "QUIT":
						io.WriteString(conn, "221 bye\r\n")
						return
					default:
						io.WriteString(conn, "250 ok\r\n")
					}
				}
			}(conn)
		}
	}()
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

func TestEmailOneMailPerLine(t *testing.T) {
	port, mails := smtpServer(t)
	c := mustGet(t, Env{"ALERT_CHANNEL": "email", "ALERT_SMTP_HOST": "127.0.0.1", "ALERT_SMTP_PORT": port,
		"ALERT_SMTP_TLS": "none", "ALERT_EMAIL_FROM": "a@x", "ALERT_EMAIL_TO": "b@x, c@x"})
	for _, s := range []string{`{"src":"t","n":1}`, `{"src":"t","n":2}`} {
		if err := c.Send(s); err != nil {
			t.Fatal(err)
		}
	}
	got := mails()
	if len(got) != 2 {
		t.Fatalf("got %d mails", len(got))
	}
	for _, want := range []string{`Subject: [alert] {"src":"t","n":1}`, "To: b@x, c@x"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("mail 1 lacks %q:\n%s", want, got[0])
		}
	}
	if !strings.Contains(got[1], `{"src":"t","n":2}`) {
		t.Errorf("mail 2 lacks body:\n%s", got[1])
	}
}

func TestEmailRefusedConnectionIsChannelError(t *testing.T) {
	c := mustGet(t, Env{"ALERT_CHANNEL": "email", "ALERT_SMTP_HOST": "127.0.0.1", "ALERT_SMTP_PORT": "9",
		"ALERT_SMTP_TLS": "none", "ALERT_EMAIL_TO": "b@x", "ALERT_HTTP_TIMEOUT": "1"})
	wantChannelError(t, c.Send("x"))
}
