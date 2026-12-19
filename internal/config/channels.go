package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"standeside-alert/internal/channel"
)

// Channel is one channel instance of channels.json: what the page's cards
// show and what a rule's to list names. Several instances may share a name —
// the numeric ID is what tells them apart, in rules, previews, errors and
// status, and it is never reused after deletion.
//
// Config maps the ALERT_* variable names the channel declares (see the
// channel package's Vars) to values. An instance reads only its own
// suffixed names, so two instances of one type never share a webhook or a
// secret. A variable that is Secret may be left out of the file and given
// through the environment instead; the environment override wins at run time
// and is never written back here.
type Channel struct {
	ID      int               `json:"id"`
	Name    string            `json:"name"`
	Type    string            `json:"type"`
	Enabled *bool             `json:"enabled,omitempty"`
	Config  map[string]string `json:"config,omitempty"`
}

// IsEnabled reports whether the instance takes part in delivery. A missing
// enabled field means enabled, the common case.
func (c Channel) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// alertEntry is the instance's ALERT_CHANNEL item: "feishu:2" for an
// instance, the bare type for one that is not saved yet.
func (c Channel) alertEntry() string {
	if c.ID > 0 {
		return c.Type + ":" + strconv.Itoa(c.ID)
	}
	return c.Type
}

// channelFileRaw is channels.json as parsed: the entries stay raw so each
// one's errors name the channel.
type channelFileRaw struct {
	NextID   int               `json:"next_id"`
	Channels []json.RawMessage `json:"channels"`
}

// channelFile is channels.json as the files save it: the id counter and the
// instances, in file order.
type channelFile struct {
	NextID   int       `json:"next_id"`
	Channels []Channel `json:"channels"`
}

// channelEntry is one raw array entry, decoded in two steps so the errors
// name the channel and the parameter key instead of a JSON offset.
type channelEntry struct {
	ID      *int                       `json:"id"`
	Name    *string                    `json:"name"`
	Type    *string                    `json:"type"`
	Enabled *bool                      `json:"enabled"`
	Config  map[string]json.RawMessage `json:"config"`
}

// parseChannels decodes and checks channels.json. Every problem names the
// file and the channel it is on.
func parseChannels(data []byte) ([]Channel, int, error) {
	var cf channelFileRaw
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cf); err != nil {
		return nil, 0, fmt.Errorf("channels.json: %v", err)
	}
	if cf.NextID < 1 {
		return nil, 0, fmt.Errorf("channels.json: next_id must be at least 1, and greater than every channel id")
	}
	channels := make([]Channel, 0, len(cf.Channels))
	seen := map[int]int{}
	for i, raw := range cf.Channels {
		where := func(c channelEntry) string {
			name := ""
			if c.Name != nil {
				name = *c.Name
			}
			if name == "" {
				return fmt.Sprintf("channels.json: channel %d: ", i+1)
			}
			return fmt.Sprintf("channels.json: channel %d (%s): ", i+1, name)
		}
		var e channelEntry
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			return nil, 0, fmt.Errorf("channels.json: channel %d: %v", i+1, err)
		}
		if e.ID == nil {
			return nil, 0, fmt.Errorf("%sid is required", where(e))
		}
		if *e.ID < 1 {
			return nil, 0, fmt.Errorf("%sid must be a positive integer", where(e))
		}
		if prev, ok := seen[*e.ID]; ok {
			return nil, 0, fmt.Errorf("%sid %d is used twice, by channel %d too", where(e), *e.ID, prev)
		}
		seen[*e.ID] = i + 1
		if e.Name == nil || *e.Name == "" {
			return nil, 0, fmt.Errorf("%sname is required", where(e))
		}
		if e.Type == nil || *e.Type == "" {
			return nil, 0, fmt.Errorf("%stype is required", where(e))
		}
		vars, ok := channel.Vars(*e.Type)
		if !ok {
			return nil, 0, fmt.Errorf("%stype %q is not a channel; known: %v", where(e), *e.Type, channel.Names())
		}
		declared := map[string]channel.Var{}
		for _, v := range vars {
			declared[v.Name] = v
		}
		config := map[string]string{}
		keys := make([]string, 0, len(e.Config))
		for k := range e.Config {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, ok := declared[k]
			if !ok {
				return nil, 0, fmt.Errorf("%sconfig key %q is not one %s reads", where(e), k, *e.Type)
			}
			if v.Internal {
				return nil, 0, fmt.Errorf("%sconfig key %q is set by the program and cannot be configured", where(e), k)
			}
			var text string
			if err := json.Unmarshal(e.Config[k], &text); err != nil {
				return nil, 0, fmt.Errorf("%sconfig %q must be a string", where(e), k)
			}
			config[k] = text
		}
		channels = append(channels, Channel{
			ID:      *e.ID,
			Name:    *e.Name,
			Type:    *e.Type,
			Enabled: e.Enabled,
			Config:  config,
		})
	}
	for _, c := range channels {
		if cf.NextID <= c.ID {
			return nil, 0, fmt.Errorf("channels.json: next_id (%d) must be greater than the largest channel id (%d), or the id would be handed out twice", cf.NextID, c.ID)
		}
	}
	if cf.NextID < 1 {
		return nil, 0, fmt.Errorf("channels.json: next_id must be at least 1")
	}
	return channels, cf.NextID, nil
}

// InstanceEnv is the environment one channel instance runs with: base, with
// the instance's config overlaid as its ALERT_* variables (suffixed with the
// instance id, bare for an instance that is not saved yet), and
// ALERT_CHANNEL naming just this instance. A variable the environment
// already provides wins — overrides are read-only — and a value the instance
// leaves empty stays empty. It is what testing an unsaved form's channel
// builds, and Snapshot.Env is it per enabled instance.
func InstanceEnv(c Channel, base channel.Env) channel.Env {
	out := channel.Env{}
	for k, v := range base {
		out[k] = v
	}
	overlayInstance(out, c, base)
	out["ALERT_CHANNEL"] = c.alertEntry()
	return out
}

// overlayInstance writes c's config into out under the names the instance
// reads, without overriding base: an environment value wins and is never
// copied anywhere else.
func overlayInstance(out channel.Env, c Channel, base channel.Env) {
	for k, v := range c.Config {
		if v == "" {
			continue
		}
		name := k
		if c.ID > 0 {
			name = channel.InstanceVar(k, c.ID)
		}
		if base[name] != "" {
			continue
		}
		out[name] = v
	}
}

// Env is the environment the enabled channels run with: base, with every
// enabled instance's config overlaid under its own ALERT_*_<id> names, and
// ALERT_CHANNEL listing the enabled instances in file order, which is the
// order the page shows and the rules' to refers to. base is normally
// channel.FromEnviron. Nothing here writes anywhere: values that came from
// the environment stay in the environment and never reach a file.
func (s *Snapshot) Env(base channel.Env) channel.Env {
	out := channel.Env{}
	for k, v := range base {
		out[k] = v
	}
	var entries []string
	for _, c := range s.Channels {
		if !c.IsEnabled() {
			continue
		}
		entries = append(entries, c.alertEntry())
		overlayInstance(out, c, base)
	}
	out["ALERT_CHANNEL"] = strings.Join(entries, ",")
	return out
}

// MissingRequired lists the channel's required variables that neither its
// config nor the environment provides, in declaration order — what the page
// marks as 必选. An instance may well be missing some and stay saved: it is
// delivery that fails, and importing a sanitized package turns such channels
// off instead of refusing them.
func MissingRequired(c Channel, getenv func(string) string) []string {
	vars, ok := channel.Vars(c.Type)
	if !ok {
		return nil
	}
	var missing []string
	for _, v := range vars {
		if !v.Required {
			continue
		}
		if c.Config[v.Name] != "" {
			continue
		}
		name := v.Name
		if c.ID > 0 {
			name = channel.InstanceVar(v.Name, c.ID)
		}
		if getenv(name) != "" {
			continue
		}
		missing = append(missing, v.Name)
	}
	return missing
}
