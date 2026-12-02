package channel

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Generic channels: anything not covered by a dedicated channel goes through webhook or exec.

// File appends to a local log; used to check the pipeline and by tests.
type File struct{ base }

// Path is the file c appends to: its ALERT_SENT_LOG, else alerts-sent.log next to
// the alert file.
func (c *File) Path() string {
	if path := c.env["ALERT_SENT_LOG"]; path != "" {
		return path
	}
	return filepath.Join(filepath.Dir(c.env["ALERTS_FILE"]), "alerts-sent.log")
}

func (c *File) Send(text string) error {
	f, err := os.OpenFile(c.Path(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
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

// Webhook POSTs {"text": line} to ALERT_WEBHOOK_URL; any 2xx is success.
type Webhook struct{ base }

func (c *Webhook) Send(text string) error {
	hook, err := c.need("ALERT_WEBHOOK_URL")
	if err != nil {
		return err
	}
	_, err = c.postJSON(hook, map[string]string{"text": text})
	return err
}

// Exec runs ALERT_EXEC_COMMAND with sh -c, giving it the line on stdin and in $ALERT_TEXT.
// Exit status 0 is success. It is the escape hatch for SMS gateways, internal tools and
// anything else without a channel. The command is killed after 3 × ALERT_HTTP_TIMEOUT.
type Exec struct{ base }

func (c *Exec) Send(text string) error {
	command, err := c.need("ALERT_EXEC_COMMAND")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*c.timeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Stdin = strings.NewReader(text + "\n")
	for k, v := range c.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, "ALERT_TEXT="+strings.ReplaceAll(text, "\x00", ""))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = time.Second // a background child holding the pipes must not hang the run
	if err := cmd.Run(); err != nil {
		return errorf("exec: %v: %s", err, clip(strings.TrimSpace(out.String()), 200))
	}
	return nil
}
