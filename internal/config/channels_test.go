package config

import (
	"strconv"
	"strings"
	"testing"

	"standeside-alert/internal/channel"
	"standeside-alert/internal/postproc"
)

// hookChannel is a minimal valid instance for tests, with a URL of its own.
func hookChannel(id int, name string) Channel {
	return Channel{
		ID: id, Name: name, Type: "webhook",
		Config: map[string]string{"ALERT_WEBHOOK_URL": "http://example.invalid/" + strconv.Itoa(id)},
	}
}

// The instances become one environment: each enabled one under its own
// suffixed ALERT_* names, in file order on ALERT_CHANNEL, disabled ones
// absent, and an environment value overriding a config value.
func TestSnapshotEnv(t *testing.T) {
	off := false
	s := Snapshot{
		Channels: []Channel{
			hookChannel(1, "a"),
			{ID: 2, Name: "b", Type: "webhook",
				Config: map[string]string{"ALERT_WEBHOOK_URL": "http://from-config.invalid", "ALERT_HTTP_TIMEOUT": "5"}},
			{ID: 3, Name: "off", Type: "webhook", Enabled: &off,
				Config: map[string]string{"ALERT_WEBHOOK_URL": "http://example.invalid/off"}},
			hookChannel(4, "a"),
		},
	}
	base := channel.Env{
		"ALERT_CHANNEL":       "legacy",
		"ALERT_WEBHOOK_URL_2": "http://from-env.invalid",
		"ALERT_HTTP_TIMEOUT":  "9",
	}
	env := s.Env(base)
	if got := env["ALERT_CHANNEL"]; got != "webhook:1,webhook:2,webhook:4" {
		t.Fatalf("ALERT_CHANNEL = %q", got)
	}
	if env["ALERT_WEBHOOK_URL_1"] != "http://example.invalid/1" {
		t.Fatalf("instance 1 = %q", env["ALERT_WEBHOOK_URL_1"])
	}
	if env["ALERT_WEBHOOK_URL_2"] != "http://from-env.invalid" {
		t.Fatalf("environment override lost: %q", env["ALERT_WEBHOOK_URL_2"])
	}
	if env["ALERT_WEBHOOK_URL_3"] != "" {
		t.Fatalf("disabled channel took part: %q", env["ALERT_WEBHOOK_URL_3"])
	}
	if env["ALERT_HTTP_TIMEOUT_2"] != "5" {
		t.Fatalf("instance 2 timeout = %q", env["ALERT_HTTP_TIMEOUT_2"])
	}
	if env["ALERT_HTTP_TIMEOUT_1"] != "" {
		t.Fatalf("instance 1 got a timeout of its own: %q", env["ALERT_HTTP_TIMEOUT_1"])
	}
	if env["ALERT_HTTP_TIMEOUT"] != "9" {
		t.Fatalf("shared fallback gone: %q", env["ALERT_HTTP_TIMEOUT"])
	}
	// base is never written to.
	if base["ALERT_CHANNEL"] != "legacy" {
		t.Fatal("base was modified")
	}

	// The environment the snapshot builds is the one the channels run from.
	list, err := channel.Get(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("Get returned %d channels", len(list))
	}
	for i, want := range []int{1, 2, 4} {
		if got := channel.ID(list[i]); got != want {
			t.Fatalf("channel %d has id %d", i, got)
		}
	}
}

// Two instances may share a name; the id is what tells them apart, here and
// everywhere else.
func TestDuplicateNamesAreDistinct(t *testing.T) {
	s := Snapshot{Channels: []Channel{hookChannel(1, "same"), hookChannel(2, "same")}}
	env := s.Env(channel.Env{})
	if got := env["ALERT_CHANNEL"]; got != "webhook:1,webhook:2" {
		t.Fatalf("ALERT_CHANNEL = %q", got)
	}
	if env["ALERT_WEBHOOK_URL_1"] == env["ALERT_WEBHOOK_URL_2"] {
		t.Fatal("the two instances share a webhook")
	}
}

// An instance that is not saved yet (no id) is tested under its bare names.
func TestInstanceEnvUnsaved(t *testing.T) {
	c := Channel{Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "http://example.invalid/new"}}
	env := InstanceEnv(c, channel.Env{"ALERT_HTTP_TIMEOUT": "3"})
	if env["ALERT_CHANNEL"] != "webhook" || env["ALERT_WEBHOOK_URL"] != "http://example.invalid/new" {
		t.Fatalf("env = %v", env)
	}
	list, err := channel.Get(env)
	if err != nil || len(list) != 1 || channel.ID(list[0]) != 0 {
		t.Fatalf("Get: %v %v", list, err)
	}
}

func TestMissingRequired(t *testing.T) {
	none := func(string) string { return "" }
	c := Channel{ID: 2, Type: "webhook"}
	if got := MissingRequired(c, none); len(got) != 1 || got[0] != "ALERT_WEBHOOK_URL" {
		t.Fatalf("missing = %v", got)
	}
	c.Config = map[string]string{"ALERT_WEBHOOK_URL": ""}
	if got := MissingRequired(c, none); len(got) != 1 {
		t.Fatalf("empty value is not a value: %v", got)
	}
	c.Config["ALERT_WEBHOOK_URL"] = "http://example.invalid/x"
	if got := MissingRequired(c, none); got != nil {
		t.Fatalf("config value not seen: %v", got)
	}
	// The environment provides what the file does not, under the suffixed
	// name, and only that name counts.
	c.Config = nil
	if got := MissingRequired(c, func(k string) string {
		if k == "ALERT_WEBHOOK_URL_2" {
			return "http://example.invalid/x"
		}
		return ""
	}); got != nil {
		t.Fatalf("env value not seen: %v", got)
	}
	if got := MissingRequired(c, func(k string) string {
		if k == "ALERT_WEBHOOK_URL" {
			return "http://example.invalid/x"
		}
		return ""
	}); len(got) != 1 {
		t.Fatalf("another instance's bare value was taken: %v", got)
	}
}

// Ids come from a counter that only grows: a deleted channel's id is never
// handed out again.
func TestStableIDs(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	a, err := s.AddChannel(hookChannel(0, "one"), "")
	if err != nil || a.ID != 1 {
		t.Fatalf("first id = %d err=%v", a.ID, err)
	}
	if _, err := s.AddChannel(hookChannel(0, "two"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveChannel(2, ""); err != nil {
		t.Fatal(err)
	}
	b, err := s.AddChannel(hookChannel(0, "three"), "")
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != 3 {
		t.Fatalf("id reused: got %d, want 3", b.ID)
	}
	if got := readAsUser(t, dir, channelsName); !strings.Contains(got, `"next_id": 4`) {
		t.Fatalf("channels.json = %s", got)
	}
	// The surviving instances still say who they are.
	env := s.Current().Env(channel.Env{})
	if got := env["ALERT_CHANNEL"]; got != "webhook:1,webhook:3" {
		t.Fatalf("ALERT_CHANNEL = %q", got)
	}
}

// A channel a rule still sends to cannot be deleted until the rule lets go.
func TestRemoveChannelRefusesReferences(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if _, err := s.AddChannel(hookChannel(0, "kept"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddChannel(hookChannel(0, "referenced"), ""); err != nil {
		t.Fatal(err)
	}
	next := s.Current().Clone()
	next.Rules = []postproc.RuleEntry{{When: `kind="x"`, Action: "raw", To: []int{2}}}
	if err := s.Save(next, s.Digest(), "rule"); err != nil {
		t.Fatal(err)
	}
	err := s.RemoveChannel(2, "")
	if err == nil || !strings.Contains(err.Error(), "rule 1") {
		t.Fatalf("delete referenced channel: %v", err)
	}
	if err := s.RemoveChannel(1, ""); err != nil {
		t.Fatalf("delete unreferenced channel: %v", err)
	}
	if err := s.RemoveChannel(7, ""); err == nil {
		t.Fatal("deleted a channel that is not there")
	}
}

func TestChannelErrors(t *testing.T) {
	tests := []struct {
		name, json, want string
	}{
		{"not an object", `[1]`, "channels.json"},
		{"no counter", `{"channels": []}`, "next_id"},
		{"counter below ids", `{"next_id": 1, "channels": [{"id": 2, "name": "x", "type": "webhook"}]}`, "next_id"},
		{"id used twice", `{"next_id": 3, "channels": [
			{"id": 1, "name": "a", "type": "webhook"}, {"id": 1, "name": "b", "type": "webhook"}]}`, "is used twice"},
		{"id missing", `{"next_id": 2, "channels": [{"name": "a", "type": "webhook"}]}`, "id is required"},
		{"id not positive", `{"next_id": 2, "channels": [{"id": 0, "name": "a", "type": "webhook"}]}`, "positive"},
		{"name missing", `{"next_id": 2, "channels": [{"id": 1, "type": "webhook"}]}`, "name is required"},
		{"type missing", `{"next_id": 2, "channels": [{"id": 1, "name": "a"}]}`, "type is required"},
		{"type unknown", `{"next_id": 2, "channels": [{"id": 1, "name": "a", "type": "smoke_signals"}]}`, "not a channel"},
		{"unknown parameter", `{"next_id": 2, "channels": [{"id": 1, "name": "a", "type": "webhook",
			"config": {"ALERT_WEBHOOK_URL": "u", "ALERT_WEBHOOK_SECRET": "x"}}]}`, "is not one webhook reads"},
		{"internal parameter", `{"next_id": 2, "channels": [{"id": 1, "name": "a", "type": "aliyunvoice",
			"config": {"ALERT_TEST_SEND": "1"}}]}`, "set by the program"},
		{"parameter not a string", `{"next_id": 2, "channels": [{"id": 1, "name": "a", "type": "email",
			"config": {"ALERT_SMTP_PORT": 587}}]}`, "must be a string"},
		{"unknown field", `{"next_id": 2, "channels": [{"id": 1, "name": "a", "type": "webhook", "webhook": "x"}]}`, "unknown field"},
	}
	for _, tt := range tests {
		_, _, err := parseChannels([]byte(tt.json))
		if err == nil {
			t.Errorf("%s: accepted", tt.name)
			continue
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error %q does not mention %q", tt.name, err, tt.want)
		}
		if !strings.HasPrefix(err.Error(), "channels.json:") {
			t.Errorf("%s: error does not name the file: %q", tt.name, err)
		}
	}
}

// The aggregate rules may carry enabled — the on/off switch the page writes
// — before the engine itself starts reading it.
func TestAggregatesAllowEnabled(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	writeAsUser(t, dir, aggregatesName, `[
		{"type": "window_burst", "name": "burst1", "when": "kind=\"a\"", "enabled": true},
		{"type": "window_burst", "name": "burst2", "when": "kind=\"b\"", "enabled": false}]`)
	if _, err := s.Reload(); err != nil {
		t.Fatalf("enabled rejected: %v", err)
	}
	rules, err := s.Current().AggregateRules(nil)
	if err != nil || rules.Len() != 2 {
		t.Fatalf("rules: %v len=%d", err, rules.Len())
	}
}
