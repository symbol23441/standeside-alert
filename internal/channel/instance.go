package channel

import (
	"fmt"
	"strconv"
	"strings"
)

// Entry is one item of ALERT_CHANNEL: a channel type, and an instance id when the
// item is written "type:id". Several instances of one type (two Feishu groups, say)
// each read their own variables, named with an _<id> suffix: ALERT_FEISHU_WEBHOOK_2.
// A bare "feishu" has ID 0 and reads the unsuffixed names, as before instances.
type Entry struct {
	Type string
	ID   int
}

func (e Entry) String() string {
	if e.ID > 0 {
		return e.Type + ":" + strconv.Itoa(e.ID)
	}
	return e.Type
}

// ParseEntries reads ALERT_CHANNEL: a comma-separated list, case-insensitive. A bare
// type listed twice counts once. An id must be a positive integer and unique across
// the list, since rules name instances by id alone.
func ParseEntries(list string) ([]Entry, error) {
	var out []Entry
	bare := map[string]bool{}
	ids := map[int]bool{}
	for _, item := range strings.Split(strings.ToLower(list), ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		typ, idText, hasID := strings.Cut(item, ":")
		typ = strings.TrimSpace(typ)
		if _, ok := Registry[typ]; !ok {
			return nil, errorf("unknown ALERT_CHANNEL=%q; known: %v", typ, Names())
		}
		if !hasID {
			if !bare[typ] {
				bare[typ] = true
				out = append(out, Entry{Type: typ})
			}
			continue
		}
		id, err := strconv.Atoi(strings.TrimSpace(idText))
		if err != nil || id <= 0 {
			return nil, errorf("ALERT_CHANNEL: %q: the id after ':' must be a positive integer", item)
		}
		if ids[id] {
			return nil, errorf("ALERT_CHANNEL: id %d is used twice", id)
		}
		ids[id] = true
		out = append(out, Entry{Type: typ, ID: id})
	}
	return out, nil
}

// instanceEnv is the environment instance id of typ sees: each variable typ
// declares takes its value from the _<id> name only, so one instance never sends
// with another's webhook or secret. A Shared variable falls back to the bare name.
func instanceEnv(env Env, typ string, id int) Env {
	out := Env{}
	for k, v := range env {
		out[k] = v
	}
	suffix := "_" + strconv.Itoa(id)
	for _, v := range declarations[typ] {
		if v.Internal {
			continue
		}
		own := env[v.Name+suffix]
		if v.Shared && own == "" {
			continue
		}
		if own == "" {
			delete(out, v.Name)
		} else {
			out[v.Name] = own
		}
	}
	return out
}

// ID is c's instance id, 0 for a channel listed by bare name.
func ID(c Channel) int {
	if i, ok := c.(interface{ InstanceID() int }); ok {
		return i.InstanceID()
	}
	return 0
}

// Records reports whether c keeps the local record of every alert (the file
// channel): rules that pick channels never leave it out.
func Records(c Channel) bool {
	_, ok := c.(interface{ KeepsRecord() })
	return ok
}

// PlacesCalls reports whether c is a phone-call channel. Its own match decides
// what it calls about; rules that pick channels never leave it out.
func PlacesCalls(c Channel) bool {
	_, ok := c.(interface{ PlacesCall() })
	return ok
}

func (*File) KeepsRecord()       {}
func (*AliyunVoice) PlacesCall() {}
func (*TencentVMS) PlacesCall()  {}

// InstanceVar is the variable name instance id uses for name.
func InstanceVar(name string, id int) string {
	if id <= 0 {
		return name
	}
	return fmt.Sprintf("%s_%d", name, id)
}
