// Package channel holds the delivery channels for alert-dispatch (Strategy pattern).
//
//	chans, err := channel.Get(env)   // by ALERT_CHANNEL, e.g. "feishu" or "feishu,email"
//	err = chans[0].Send("one line of text")
//
// Every channel implements exactly one method, Send(text). The text is the raw
// alert line; a channel may wrap it in its own envelope but never alters it.
// Adding a channel = implement Channel, register its constructor in Registry.
// Sending to several channels, and retrying the ones that failed, is the dispatcher's job.
//
// Files: channel.go (interface, registry), base.go (shared HTTP helpers),
// chat.go (group bots), push.go (phone push), voice.go (phone calls), generic.go
// (file, webhook, exec), email.go.
package channel

import (
	"fmt"
	"os"
	"sort"
	"strings"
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

// readByPeople is implemented (ReadByPeople) by channels whose messages people read. The dispatcher
// post-processes (filters, renders) alerts for them; every other channel (file, webhook,
// exec, phone calls) always gets the alert as written, because a program reads it, it
// is the record, or it has its own selection.
type readByPeople interface{ ReadByPeople() }

// ForPeople reports whether c's messages are read by people and so get post-processed.
func ForPeople(c Channel) bool {
	_, ok := c.(readByPeople)
	return ok
}

func (*Email) ReadByPeople()      {}
func (*Feishu) ReadByPeople()     {}
func (*Dingtalk) ReadByPeople()   {}
func (*Wecom) ReadByPeople()      {}
func (*Slack) ReadByPeople()      {}
func (*Discord) ReadByPeople()    {}
func (*Teams) ReadByPeople()      {}
func (*GoogleChat) ReadByPeople() {}
func (*Telegram) ReadByPeople()   {}
func (*Ntfy) ReadByPeople()       {}
func (*Gotify) ReadByPeople()     {}
func (*Bark) ReadByPeople()       {}

// Registry maps ALERT_CHANNEL values to constructors.
var Registry = map[string]func(Env) Channel{
	// local
	"file": func(e Env) Channel { return &File{base{env: e, name: "file"}} },
	"exec": func(e Env) Channel { return &Exec{base{env: e, name: "exec"}} },
	// group chat bots
	"feishu":     func(e Env) Channel { return &Feishu{base{env: e, name: "feishu"}} },
	"dingtalk":   func(e Env) Channel { return &Dingtalk{base{env: e, name: "dingtalk"}} },
	"wecom":      func(e Env) Channel { return &Wecom{base{env: e, name: "wecom"}} },
	"slack":      func(e Env) Channel { return &Slack{base{env: e, name: "slack"}} },
	"discord":    func(e Env) Channel { return &Discord{base{env: e, name: "discord"}} },
	"teams":      func(e Env) Channel { return &Teams{base{env: e, name: "teams"}} },
	"googlechat": func(e Env) Channel { return &GoogleChat{base{env: e, name: "googlechat"}} },
	"telegram":   func(e Env) Channel { return &Telegram{base{env: e, name: "telegram"}} },
	// phone push
	"ntfy":   func(e Env) Channel { return &Ntfy{base{env: e, name: "ntfy"}} },
	"gotify": func(e Env) Channel { return &Gotify{base{env: e, name: "gotify"}} },
	"bark":   func(e Env) Channel { return &Bark{base{env: e, name: "bark"}} },
	// phone calls
	"aliyunvoice": func(e Env) Channel { return &AliyunVoice{base{env: e, name: "aliyunvoice"}} },
	"tencentvms":  func(e Env) Channel { return &TencentVMS{base{env: e, name: "tencentvms"}} },
	// generic
	"email":   func(e Env) Channel { return &Email{base{env: e, name: "email"}} },
	"webhook": func(e Env) Channel { return &Webhook{base{env: e, name: "webhook"}} },
}

// Get returns the channels named in ALERT_CHANNEL: one name or a comma-separated list
// ("feishu,email"), case-insensitive, duplicates ignored. Empty means no channel.
// An item may name an instance, "feishu:2"; see Entry.
func Get(env Env) ([]Channel, error) {
	entries, err := ParseEntries(env["ALERT_CHANNEL"])
	if err != nil {
		return nil, err
	}
	var list []Channel
	for _, e := range entries {
		var ch Channel
		if e.ID > 0 {
			ch = Registry[e.Type](instanceEnv(env, e.Type, e.ID))
			if s, ok := ch.(interface{ setInstanceID(int) }); ok {
				s.setInstanceID(e.ID)
			}
		} else {
			ch = Registry[e.Type](env)
		}
		if v, ok := ch.(interface{ Validate() error }); ok {
			if err := v.Validate(); err != nil {
				return nil, err
			}
		}
		list = append(list, ch)
	}
	return list, nil
}

// Names returns the registered channel names, sorted.
func Names() []string {
	names := make([]string, 0, len(Registry))
	for k := range Registry {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
