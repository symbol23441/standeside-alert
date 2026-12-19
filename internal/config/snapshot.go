package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"standeside-alert/internal/aggregate"
	"standeside-alert/internal/postproc"
)

// Snapshot is one validated configuration set: the four files as data, plus
// the templates the rules name. The store holds one; a caller edits a Clone
// and hands it back to Save.
type Snapshot struct {
	// Settings is settings.json as saved. Environment overrides are not
	// applied here — Resolved applies them for a run.
	Settings Settings
	// NextID is the id the next added channel gets. It only ever grows, so
	// an id is never reused after its channel is deleted.
	NextID int
	// Channels is every instance, in file order, enabled or not. Rules name
	// them by ID.
	Channels []Channel
	// Rules is the ordered dispatch rules, channels named by id.
	Rules []postproc.RuleEntry
	// Aggregates is aggregates.json as saved, the aggregate package's array.
	Aggregates []byte
	// Templates is the templates/ files the rules may name: file name to
	// content. Files the page did not write (a stray note, say) are left
	// alone and not part of the set.
	Templates map[string]string
}

// Clone is a deep copy, for editing before a Save.
func (s *Snapshot) Clone() *Snapshot {
	out := &Snapshot{
		Settings:   cloneSettings(s.Settings),
		NextID:     s.NextID,
		Channels:   make([]Channel, len(s.Channels)),
		Rules:      append([]postproc.RuleEntry(nil), s.Rules...),
		Aggregates: append([]byte(nil), s.Aggregates...),
		Templates:  make(map[string]string, len(s.Templates)),
	}
	for i, c := range s.Channels {
		out.Channels[i] = c
		out.Channels[i].Config = make(map[string]string, len(c.Config))
		for k, v := range c.Config {
			out.Channels[i].Config[k] = v
		}
	}
	for k, v := range s.Templates {
		out.Templates[k] = v
	}
	return out
}

// Channel is the instance with that id, and whether there is one.
func (s *Snapshot) Channel(id int) (Channel, bool) {
	for _, c := range s.Channels {
		if c.ID == id {
			return c, true
		}
	}
	return Channel{}, false
}

// AggregateRules compiles aggregates.json against the aggregate package, the
// way the dispatcher does. loc is the zone window_count periods align in,
// from the resolved ALERT_TZ; nil is UTC.
func (s *Snapshot) AggregateRules(loc *time.Location) (*aggregate.Rules, error) {
	return aggregate.Parse(s.Aggregates, loc)
}

// cloneSettings copies every pointer, so editing a clone never reaches back
// into the set the store is using.
func cloneSettings(s Settings) Settings {
	out := Settings{}
	if s.AlertsFile != nil {
		v := *s.AlertsFile
		out.AlertsFile = &v
	}
	if s.StateFile != nil {
		v := *s.StateFile
		out.StateFile = &v
	}
	if s.SentLog != nil {
		v := *s.SentLog
		out.SentLog = &v
	}
	if s.WebListen != nil {
		v := *s.WebListen
		out.WebListen = &v
	}
	if s.WebToken != nil {
		v := *s.WebToken
		out.WebToken = &v
	}
	if s.TZ != nil {
		v := *s.TZ
		out.TZ = &v
	}
	if s.BatchMax != nil {
		v := *s.BatchMax
		out.BatchMax = &v
	}
	if s.MinIntervalMs != nil {
		v := *s.MinIntervalMs
		out.MinIntervalMs = &v
	}
	if s.FailAlertAfter != nil {
		v := *s.FailAlertAfter
		out.FailAlertAfter = &v
	}
	if s.MaxMsgBytes != nil {
		v := *s.MaxMsgBytes
		out.MaxMsgBytes = &v
	}
	if s.RetryMax != nil {
		v := *s.RetryMax
		out.RetryMax = &v
	}
	if s.RetryBackoffSec != nil {
		v := *s.RetryBackoffSec
		out.RetryBackoffSec = &v
	}
	if s.RetryBackoffMaxSec != nil {
		v := *s.RetryBackoffMaxSec
		out.RetryBackoffMaxSec = &v
	}
	if s.RetryQueueMax != nil {
		v := *s.RetryQueueMax
		out.RetryQueueMax = &v
	}
	if s.Rotate != nil {
		v := *s.Rotate
		out.Rotate = &v
	}
	if s.RotateMaxBytes != nil {
		v := *s.RotateMaxBytes
		out.RotateMaxBytes = &v
	}
	if s.RetainDays != nil {
		v := *s.RetainDays
		out.RetainDays = &v
	}
	if s.Compress != nil {
		v := *s.Compress
		out.Compress = &v
	}
	return out
}

// setBytes is one configuration set as file bytes, the shape reads and
// writes agree on.
type setBytes struct {
	settings, channels, rules, aggregates []byte
	templates                             map[string]string
}

// digestOf identifies a set's byte content: the four files, then the
// templates in name order. Hand edits — whitespace included — change it,
// which is what the save conflict check compares.
func digestOf(sb setBytes) string {
	h := sha256.New()
	for _, f := range []struct {
		name string
		data []byte
	}{
		{settingsName, sb.settings}, {channelsName, sb.channels},
		{rulesName, sb.rules}, {aggregatesName, sb.aggregates},
	} {
		fmt.Fprintf(h, "%s\x00%d\x00", f.name, len(f.data))
		h.Write(f.data)
	}
	names := make([]string, 0, len(sb.templates))
	for name := range sb.templates {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(h, "%s/%s\x00%d\x00", templatesName, name, len(sb.templates[name]))
		h.Write([]byte(sb.templates[name]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// readSet reads the set files that are there and leaves the missing ones
// nil. A read error other than not-exist is an error. Template files the set
// could name (a valid template name) are read; anything else in templates/
// is not the set's business.
func readSet(dir string) (setBytes, error) {
	var sb setBytes
	for _, f := range []struct {
		name string
		slot *[]byte
	}{
		{settingsName, &sb.settings}, {channelsName, &sb.channels},
		{rulesName, &sb.rules}, {aggregatesName, &sb.aggregates},
	} {
		data, err := os.ReadFile(filepath.Join(dir, f.name))
		if err != nil && !os.IsNotExist(err) {
			return sb, fmt.Errorf("%s: %v", f.name, err)
		}
		*f.slot = data
	}
	return sb, readTemplates(dir, &sb)
}

func readTemplates(dir string, sb *setBytes) error {
	entries, err := os.ReadDir(filepath.Join(dir, templatesName))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %v", templatesName, err)
	}
	sb.templates = map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !postproc.ValidTemplateName(e.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, templatesName, e.Name()))
		if err != nil {
			return fmt.Errorf("%s/%s: %v", templatesName, e.Name(), err)
		}
		sb.templates[e.Name()] = string(data)
	}
	return nil
}

// loadSet is readSet plus the rule that a set file must be there: after
// initialization the four files are the set, and one gone missing is a
// problem to report, not an empty configuration to run with.
func loadSet(dir string) (setBytes, error) {
	sb, err := readSet(dir)
	if err != nil {
		return sb, err
	}
	for _, f := range []string{settingsName, channelsName, rulesName, aggregatesName} {
		if len(sbField(sb, f)) == 0 {
			return sb, fmt.Errorf("%s: file is missing or empty", f)
		}
	}
	return sb, nil
}

func sbField(sb setBytes, name string) []byte {
	switch name {
	case settingsName:
		return sb.settings
	case channelsName:
		return sb.channels
	case rulesName:
		return sb.rules
	case aggregatesName:
		return sb.aggregates
	}
	return nil
}

// compileSet validates a whole set and returns it as a Snapshot. Every
// problem is reported naming the file and the entry it is on. templatesDir
// is the directory the rules' templates are read from, so a staged set is
// validated against its own staged templates.
func compileSet(sb setBytes, templatesDir string) (*Snapshot, error) {
	var snap Snapshot
	settings, err := decodeSettings(sb.settings)
	if err != nil {
		return nil, fmt.Errorf("settings.json: %v", err)
	}
	snap.Settings = settings
	loc, err := checkSettings(settings)
	if err != nil {
		return nil, fmt.Errorf("settings.json: %v", err)
	}
	snap.Channels, snap.NextID, err = parseChannels(sb.channels)
	if err != nil {
		return nil, err
	}
	snap.Templates = sb.templates
	names := make([]string, 0, len(sb.templates))
	for name := range sb.templates {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !postproc.ValidTemplateName(name) {
			return nil, fmt.Errorf("%s/%s: not a valid template file name", templatesName, name)
		}
		if err := postproc.CheckTemplate(sb.templates[name]); err != nil {
			return nil, fmt.Errorf("%s/%s: %v", templatesName, name, err)
		}
	}
	if err := postproc.Check(sb.rules, templatesDir, postproc.Options{Location: loc}); err != nil {
		return nil, fmt.Errorf("rules.json: %v", err)
	}
	snap.Rules, err = postproc.Entries(sb.rules)
	if err != nil {
		return nil, fmt.Errorf("rules.json: %v", err)
	}
	have := map[int]bool{}
	for _, c := range snap.Channels {
		have[c.ID] = true
	}
	for i, r := range snap.Rules {
		for _, id := range r.To {
			if !have[id] {
				return nil, fmt.Errorf("rules.json: rule %d sends to channel %d, which is not a configured channel", i+1, id)
			}
		}
	}
	if err := aggregate.Check(sb.aggregates); err != nil {
		return nil, fmt.Errorf("aggregates.json: %v", err)
	}
	snap.Aggregates = normalizeJSON(sb.aggregates)
	return &snap, nil
}

// snapshotBytes is a Snapshot as the files it saves to.
func snapshotBytes(snap *Snapshot) (setBytes, error) {
	var sb setBytes
	settings, err := marshalJSON(snap.Settings)
	if err != nil {
		return sb, err
	}
	sb.settings = settings
	channels, err := marshalJSON(channelFile{NextID: snap.NextID, Channels: snap.Channels})
	if err != nil {
		return sb, err
	}
	sb.channels = channels
	rules, err := marshalRules(snap.Rules)
	if err != nil {
		return sb, err
	}
	sb.rules = rules
	sb.aggregates = normalizeJSON(snap.Aggregates)
	sb.templates = snap.Templates
	return sb, nil
}

// marshalJSON is the one JSON layout the set's files use: indented, without
// HTML escaping (webhook URLs carry &), with a trailing newline.
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// marshalRules is rules.json: the postproc file layout, same JSON layout.
func marshalRules(entries []postproc.RuleEntry) ([]byte, error) {
	if entries == nil {
		entries = []postproc.RuleEntry{}
	}
	return marshalJSON(entries)
}

// normalizeJSON trims a raw JSON document to one trailing newline, so bytes
// that mean the same thing round-trip to the same file.
func normalizeJSON(data []byte) []byte {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return trimmed
	}
	return append(trimmed, '\n')
}
