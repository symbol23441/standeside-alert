package channel

import (
	"bufio"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
)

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
