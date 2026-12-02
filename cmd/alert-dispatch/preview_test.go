package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// previewCase is one --preview invocation: rules and templates loaded the way a
// run loads them, then one alert, compared as text.
type previewCase struct {
	name      string
	rules     string // "" means ALERT_RULES is not set
	templates map[string]string
	tz        string
	maxBytes  int // 0 keeps the default
	arg       string
	stdin     string
	want      string
	exit      int
	errHas    string
}

func TestPreview(t *testing.T) {
	long := `{"kind":"` + strings.Repeat("x", 40) + `"}`
	rawLine := `{"kind":`
	marked := mark(rawLine) // what the preview must produce: one prefix, not two
	self := `{"src":"alert-dispatch","kind":"dispatch_failing","consecutive_failures":3}`
	cases := []previewCase{
		{
			name: "no rules",
			arg:  `{"kind":"lag"}`,
			want: "rule: none\naction: raw\nreason: ALERT_RULES is not set\n---\n{\"kind\":\"lag\"}\n",
		},
		{
			name:      "render",
			rules:     `[{"when": "kind=\"verify_failed\"", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{"t.tmpl": "FAIL ${kind}"},
			arg:       `{"kind":"verify_failed"}`,
			want:      "rule: 1  when: kind=\"verify_failed\"\naction: render\n---\nFAIL verify_failed\n",
		},
		{
			name:      "filter has no message",
			rules:     `[{"when": "kind=\"heartbeat\"", "action": "filter"}]`,
			templates: map[string]string{},
			arg:       `{"kind":"heartbeat","src":"a"}`,
			want:      "rule: 1  when: kind=\"heartbeat\"\naction: filter\n",
		},
		{
			name:      "no match",
			rules:     `[{"when": "kind=\"verify_failed\"", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{"t.tmpl": "FAIL ${kind}"},
			arg:       `{"kind":"lag"}`,
			want:      "rule: none\naction: raw\n---\n{\"kind\":\"lag\"}\n",
		},
		{
			name:      "empty when is printed as written",
			rules:     `[{"when": "", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{"t.tmpl": "MSG ${kind}"},
			arg:       `{"kind":"lag"}`,
			want:      "rule: 1  when: \naction: render\n---\nMSG lag\n",
		},
		{
			name:      "second rule is 1-based",
			rules:     `[{"when": "kind=\"heartbeat\"", "action": "filter"}, {"when": "kind=\"lag\"", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{"t.tmpl": "LAG ${src}"},
			arg:       `{"kind":"lag","src":"c"}`,
			want:      "rule: 2  when: kind=\"lag\"\naction: render\n---\nLAG c\n",
		},
		{
			name:      "unparsable line keeps the single mark",
			rules:     `[{"when": "", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{"t.tmpl": "${kind}"},
			arg:       rawLine,
			want:      "rule: none\naction: raw\nreason: not valid JSON: invalid character 'u' looking for beginning of value\n---\n" + marked + "\n",
		},
		{
			name:      "self-alert is raw and names no rule",
			rules:     `[{"when": "", "action": "filter"}]`,
			templates: map[string]string{},
			arg:       self,
			want:      "rule: none\naction: raw\nreason: dispatch_failing self-alert is not post-processed\n---\n" + self + "\n",
		},
		{
			name:      "small max bytes truncates the message a channel would get",
			rules:     `[{"when": "", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{"t.tmpl": "[${kind}]"},
			maxBytes:  30,
			arg:       long,
			want:      "rule: 1  when: \naction: render\n---\n...[truncated 42 bytes]\n",
		},
		{
			name:      "fallback says why",
			rules:     `[{"when": "kind=\"empty\"", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{"t.tmpl": "${msg}"},
			arg:       `{"kind":"empty","msg":"  "}`,
			want:      "rule: 1  when: kind=\"empty\"\naction: raw\nreason: rendered message is empty\n---\n{\"kind\":\"empty\",\"msg\":\"  \"}\n",
		},
		{
			name:  "stdin is one alert, trailing newline trimmed",
			rules: `[{"when": "", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{
				"t.tmpl": "MSG ${kind}",
			},
			stdin: "{\"kind\":\"from-stdin\"}\n",
			want:  "rule: 1  when: \naction: render\n---\nMSG from-stdin\n",
		},
		{
			name:   "bad rules",
			rules:  `[{"action":"render","template":"missing.tmpl"}]`,
			exit:   1,
			errHas: "ALERT_RULES",
		},
		{
			name:  "bad timezone",
			rules: `[{"when": "", "action": "render", "template": "t.tmpl"}]`,
			templates: map[string]string{
				"t.tmpl": "${kind}",
			},
			tz:     "Not/AZone",
			arg:    `{"kind":"lag"}`,
			exit:   1,
			errHas: "ALERT_TZ",
		},
		{
			name:   "bad timezone with no rules",
			tz:     "Not/AZone",
			arg:    `{"kind":"lag"}`,
			exit:   1,
			errHas: "ALERT_TZ",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetPreview(t)
			if c.maxBytes != 0 {
				cfg.maxMsgBytes = c.maxBytes
			}
			if c.rules != "" {
				if c.errHas == "ALERT_RULES" {
					writeRules(t, c.rules, c.templates) // preview itself must reject it
				} else {
					loadRulesJSON(t, c.rules, c.templates)
				}
			}
			if c.tz != "" {
				t.Setenv("ALERT_TZ", c.tz)
			}
			var out, errb bytes.Buffer
			code := preview(c.arg, strings.NewReader(c.stdin), &out, &errb)
			if code != c.exit {
				t.Fatalf("exit %d, want %d; stderr %q stdout %q", code, c.exit, errb.String(), out.String())
			}
			if c.exit != 0 {
				if out.Len() != 0 {
					t.Fatalf("stdout %q, want empty", out.String())
				}
				if !strings.Contains(errb.String(), c.errHas) {
					t.Fatalf("stderr %q does not contain %q", errb.String(), c.errHas)
				}
				return
			}
			if out.String() != c.want {
				t.Fatalf("stdout\n%q\nwant\n%q", out.String(), c.want)
			}
		})
	}
}

// A preview opens no channel, no state file and no alerts file.
func TestPreviewTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	resetPreview(t)
	cfg.alertsFile = filepath.Join(dir, "alerts.ndjson")
	cfg.stateFile = filepath.Join(dir, "state")
	cfg.sentLog = filepath.Join(dir, "sent.log")
	state := []byte(`{"inode": 7, "offset": 3, "consecutive_failures": 0}`)
	if err := os.WriteFile(cfg.stateFile, state, 0o644); err != nil {
		t.Fatal(err)
	}
	loadRulesJSON(t, `[{"when": "", "action": "render", "template": "t.tmpl"}]`, map[string]string{"t.tmpl": "X ${n}"})

	var out, errb bytes.Buffer
	if code := preview(`{"n":1}`, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("exit %d stderr %q", code, errb.String())
	}
	if _, err := os.Stat(cfg.alertsFile); !os.IsNotExist(err) {
		t.Fatalf("alerts file: %v", err)
	}
	if _, err := os.Stat(cfg.sentLog); !os.IsNotExist(err) {
		t.Fatalf("sent log: %v", err)
	}
	after, err := os.ReadFile(cfg.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(state) {
		t.Fatalf("state changed from %s to %s", state, after)
	}
	if chans != nil {
		t.Fatalf("channels loaded: %d", len(chans))
	}
}

// writeRules lays down a rules file the way loadRulesJSON does, but does not load it.
func writeRules(t *testing.T, body string, templates map[string]string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tmpl := range templates {
		if err := os.WriteFile(filepath.Join(dir, "templates", name), []byte(tmpl), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "rules.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.rulesFile = path
}

func resetPreview(t *testing.T) {
	t.Helper()
	cfg = config{maxMsgBytes: 4000, channel: "file"}
	rules = nil
	chans = nil
	t.Cleanup(func() { rules, chans = nil, nil })
}
