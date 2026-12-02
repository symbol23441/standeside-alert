package postproc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"standeside-alert/internal/match"
)

// config writes a rules file and its templates into a temp dir and returns the rules path.
func config(t *testing.T, rules string, templates map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range templates {
		if err := os.WriteFile(filepath.Join(dir, "templates", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "rules.json")
	if err := os.WriteFile(path, []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustLoad(t *testing.T, rules string, templates map[string]string) *Rules {
	t.Helper()
	return mustLoadIn(t, rules, templates, nil)
}

func mustLoadIn(t *testing.T, rules string, templates map[string]string, loc *time.Location) *Rules {
	t.Helper()
	r, err := Load(config(t, rules, templates), Options{Location: loc})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return r
}

const renderAll = `[{"when": "", "action": "render", "template": "t.tmpl"}]`

func TestRender(t *testing.T) {
	cases := []struct {
		name, tmpl, line, want string
	}{
		{"fields", "【告警】${src} / ${kind}\n${msg}", `{"src":"my-app","kind":"verify_failed","msg":"a.bin 校验失败"}`,
			"【告警】my-app / verify_failed\na.bin 校验失败"},
		{"nested", "code=${detail.code}", `{"detail":{"code":"E42"}}`, "code=E42"},
		{"missing", "host=${host} sub=${detail.x}", `{"detail":{}}`, "host=- sub=-"},
		{"path through a non-object", "x=${msg.a}", `{"msg":"text"}`, "x=-"},
		{"number", "code=${exit_code}", `{"exit_code":2}`, "code=2"},
		{"big number kept exactly", "id=${id}", `{"id":12345678901234567890}`, "id=12345678901234567890"},
		{"bool", "call=${phone_call}", `{"phone_call":true}`, "call=true"},
		{"null", "v=${v}", `{"v":null}`, "v=null"},
		{"object as JSON", "d=${d}", `{"d":{"a":1,"b":"<x>"}}`, `d={"a":1,"b":"<x>"}`},
		{"array as JSON", "d=${d}", `{"d":[1,"a"]}`, `d=[1,"a"]`},
		{"lone dollar is literal", "cost $5 ${n}", `{"n":"x"}`, "cost $5 x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := mustLoad(t, renderAll, map[string]string{"t.tmpl": c.tmpl})
			got := r.Apply(c.line)
			if got.Action != Render || got.Text != c.want {
				t.Fatalf("got %+v, want render %q", got, c.want)
			}
		})
	}
}

func TestNoRulesMeansRaw(t *testing.T) {
	var none *Rules
	if got := none.Apply(`{"a":1}`); got.Action != Raw || got.Rule != -1 || got.Reason != "" {
		t.Fatalf("nil rules: got %+v", got)
	}
	empty := mustLoad(t, `[]`, nil)
	if got := empty.Apply(`{"a":1}`); got.Action != Raw || got.Rule != -1 || got.Reason != "" {
		t.Fatalf("empty rules: got %+v", got)
	}
}

// A problem with the alert itself sends it as written and says why.
func TestFallsBackToRaw(t *testing.T) {
	cases := []struct {
		name, tmpl, line string
	}{
		{"not JSON", "${a}", `{"a":`},
		{"[unparsable] marked", "${a}", `[unparsable] {"a":1`},
		{"array", "${a}", `[1,2]`},
		{"string", "${a}", `"x"`},
		{"two objects", "${a}", `{"a":1}{"a":2}`},
		{"empty result", "${a}", `{"a":""}`},
		{"blank result", "  \n${a}\n", `{"a":" "}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := mustLoad(t, renderAll, map[string]string{"t.tmpl": c.tmpl})
			got := r.Apply(c.line)
			if got.Action != Raw || got.Reason == "" {
				t.Fatalf("got %+v, want raw with a reason", got)
			}
		})
	}
}

func TestConfigErrors(t *testing.T) {
	ok := map[string]string{"t.tmpl": "${a}"}
	cases := []struct {
		name, rules string
		templates   map[string]string
	}{
		{"not JSON", `[{"action":`, ok},
		{"not a list", `{"action":"render"}`, ok},
		{"unknown key", `[{"action":"render","template":"t.tmpl","colour":"red"}]`, ok},
		{"unknown action", `[{"action":"shout","template":"t.tmpl"}]`, ok},
		{"no action", `[{"template":"t.tmpl"}]`, ok},
		{"no template", `[{"action":"render"}]`, ok},
		{"missing template", `[{"action":"render","template":"nope.tmpl"}]`, ok},
		{"template outside dir", `[{"action":"render","template":"../rules.json"}]`, ok},
		{"unclosed placeholder", renderAll, map[string]string{"t.tmpl": "x ${a"}},
		{"empty placeholder", renderAll, map[string]string{"t.tmpl": "x ${}"}},
		{"bad path", renderAll, map[string]string{"t.tmpl": "x ${a..b}"}},
		{"bad matcher syntax", `[{"when":"kind=verify_failed","action":"render","template":"t.tmpl"}]`, ok},
		{"invalid regex", `[{"when":"src=~\"[\"","action":"render","template":"t.tmpl"}]`, ok},
		{"bad matcher in the second rule", `[{"action":"render","template":"t.tmpl"},{"when":"kind=","action":"render","template":"t.tmpl"}]`, ok},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Load(config(t, c.rules, c.templates), Options{}); err == nil {
				t.Fatal("Load accepted a bad config")
			}
		})
	}
	if _, err := Load(filepath.Join(t.TempDir(), "absent.json"), Options{}); err == nil {
		t.Fatal("Load accepted a missing rules file")
	}
}

// Check is the validation Load does, on the rules bytes instead of a path.
// The templates directory is the one Load would use, next to the rules file.
func TestCheck(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "templates")
	if err := os.Mkdir(tmpl, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpl, "t.tmpl"), []byte("${kind}"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok := []byte(`[{"when": "kind=\"a\"", "action": "render", "template": "t.tmpl"}]` + "\n")
	if err := Check(ok, tmpl, Options{}); err != nil {
		t.Fatalf("Check(ok) = %v", err)
	}
	bad := []struct {
		name string
		data string
	}{
		{"not JSON", `[{"action":`},
		{"unknown matcher", `[{"when": "kind=a", "action": "render", "template": "t.tmpl"}]`},
		{"unknown template", `[{"when": "", "action": "render", "template": "missing.tmpl"}]`},
		{"filter with template", `[{"when": "", "action": "filter", "template": "t.tmpl"}]`},
	}
	for _, c := range bad {
		if err := Check([]byte(c.data), tmpl, Options{}); err == nil {
			t.Errorf("Check(%s) accepted bad rules", c.name)
		}
	}
	// Check does not read a rules file, so a missing one is not its error.
	if _, err := os.Stat(filepath.Join(dir, "rules.json")); !os.IsNotExist(err) {
		t.Fatalf("Check wrote a rules file: %v", err)
	}
}

// Check is the same validation Load does, on bytes instead of a file. A template
// that does not parse is an error and nothing about it is read from disk.
func TestCheckTemplate(t *testing.T) {
	if err := CheckTemplate("x ${a"); err == nil || !strings.Contains(err.Error(), "unclosed") {
		t.Fatalf("CheckTemplate(unclosed) = %v", err)
	}
	if err := CheckTemplate("x ${_other}"); err == nil {
		t.Fatal("CheckTemplate accepted an unknown _ placeholder")
	}
	if err := CheckTemplate("ok ${kind}\n${_rest}"); err != nil {
		t.Fatalf("CheckTemplate(ok) = %v", err)
	}
	if err := CheckTemplate(""); err != nil {
		t.Fatalf("CheckTemplate(empty) = %v", err)
	}
}

// ValidTemplateName is the file name a template may have.
func TestValidTemplateName(t *testing.T) {
	for _, name := range []string{"a", "a.tmpl", "A1", "a.b-c_d", "9", "a..b"} {
		if !ValidTemplateName(name) {
			t.Errorf("ValidTemplateName(%q) = false", name)
		}
	}
	for _, name := range []string{"", ".hidden", "../x", "a/b", `a\b`, "-bad", "a b", ".", ".."} {
		if ValidTemplateName(name) {
			t.Errorf("ValidTemplateName(%q) = true", name)
		}
	}
	long := "a" + strings.Repeat("b", 64)
	if ValidTemplateName(long) {
		t.Errorf("a 65-byte name was accepted")
	}
	if !ValidTemplateName(long[:64]) {
		t.Errorf("a 64-byte name was rejected")
	}
}

// Referencing reports the 1-based numbers of the rules that name a template.
func TestReferencing(t *testing.T) {
	rules := `[
		{"when": "kind=\"a\"", "action": "render", "template": "used.tmpl"},
		{"when": "", "action": "filter"},
		{"when": "kind=\"c\"", "action": "render", "template": "used.tmpl"}
	]`
	path := config(t, rules, map[string]string{"used.tmpl": "x", "other.tmpl": "y"})
	r, err := Load(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Referencing("used.tmpl"); strings.Trim(fmtInts(got), " ") != "1 3" {
		t.Fatalf("Referencing(used) = %v", got)
	}
	if got := r.Referencing("other.tmpl"); len(got) != 0 {
		t.Fatalf("Referencing(other) = %v", got)
	}
}

func fmtInts(ns []int) string {
	var b strings.Builder
	for _, n := range ns {
		fmt.Fprintf(&b, " %d", n)
	}
	return b.String()
}

// The first rule decides; later rules are not consulted.
func TestFirstRuleWins(t *testing.T) {
	r := mustLoad(t, `[{"action":"render","template":"a.tmpl"},{"action":"render","template":"b.tmpl"}]`,
		map[string]string{"a.tmpl": "A ${n}", "b.tmpl": "B ${n}"})
	if got := r.Apply(`{"n":1}`); got.Text != "A 1" || got.Rule != 0 {
		t.Fatalf("got %+v", got)
	}
}

// A rule's when selects which alerts it renders. The first match wins; no match sends the line as written.
func TestRuleSelection(t *testing.T) {
	rules := `[
		{"when": "kind=\"verify_failed\"", "action": "render", "template": "fail.tmpl"},
		{"when": "phone_call=\"true\"", "action": "render", "template": "call.tmpl"},
		{"when": "src=~\"my-app.*\", kind!=\"ok\"", "action": "render", "template": "src.tmpl"},
		{"when": "n=\"2\"", "action": "render", "template": "num.tmpl"},
		{"when": "msg=\"a, \\\"b\\\"\"", "action": "render", "template": "msg.tmpl"}
	]`
	tmpls := map[string]string{
		"fail.tmpl": "FAIL ${kind}",
		"call.tmpl": "CALL ${kind}",
		"src.tmpl":  "SRC ${src}",
		"num.tmpl":  "NUM ${n}",
		"msg.tmpl":  "MSG ${msg}",
	}
	line := `{"kind":"verify_failed","src":"my-app-1","phone_call":true,"n":2}`
	cases := []struct {
		name, alert, text string
		rule              int
		raw               bool
	}{
		{"first match wins", line, "FAIL verify_failed", 0, false},
		{"bool as json text", `{"kind":"x","phone_call":true}`, "CALL x", 1, false},
		{"later rule, every matcher", `{"kind":"lag","src":"my-app-9"}`, "SRC my-app-9", 2, false},
		{"one matcher fails", `{"kind":"ok","src":"my-app-9"}`, "", 0, true},
		{"number as json text", `{"n":2}`, "NUM 2", 3, false},
		{"regex is anchored", `{"kind":"lag","src":"x-my-app-9"}`, "", 0, true},
		{"missing field is not the value", `{"src":"api"}`, "", 0, true},
		{"comma and quotes inside the value", `{"msg":"a, \"b\""}`, "MSG a, \"b\"", 4, false},
	}
	r := mustLoad(t, rules, tmpls)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := r.Apply(c.alert)
			if c.raw {
				if got.Action != Raw || got.Rule != -1 || got.Reason != "" {
					t.Fatalf("got %+v, want raw with no reason", got)
				}
				return
			}
			if got.Action != Render || got.Text != c.text || got.Rule != c.rule {
				t.Fatalf("got %+v, want render %q by rule %d", got, c.text, c.rule)
			}
		})
	}

	// An empty condition matches every alert, so it is the fallback.
	fallback := mustLoad(t, `[
		{"when": "kind=\"verify_failed\"", "action": "render", "template": "fail.tmpl"},
		{"when": "", "action": "render", "template": "msg.tmpl"}
	]`, tmpls)
	if got := fallback.Apply(`{"kind":"other","msg":"hi"}`); got.Action != Render || got.Text != "MSG hi" || got.Rule != 1 {
		t.Fatalf("empty when: got %+v", got)
	}
	if got := fallback.Apply(line); got.Text != "FAIL verify_failed" || got.Rule != 0 {
		t.Fatalf("first still wins over an empty when: got %+v", got)
	}
}

// A filter rule keeps the alert off the message; it names no template and produces no text.
func TestFilter(t *testing.T) {
	r := mustLoad(t, `[
		{"when": "kind=\"heartbeat\"", "action": "filter"},
		{"when": "", "action": "render", "template": "t.tmpl"}
	]`, map[string]string{"t.tmpl": "MSG ${kind}"})

	got := r.Apply(`{"kind":"heartbeat","src":"a"}`)
	if got.Action != Filter || got.Text != "" || got.Rule != 0 || got.Reason != "" {
		t.Fatalf("got %+v, want filter by rule 0", got)
	}
	// A later rule still renders an alert the filter does not match.
	if got := r.Apply(`{"kind":"lag"}`); got.Action != Render || got.Text != "MSG lag" || got.Rule != 1 {
		t.Fatalf("later rule: got %+v", got)
	}
	// An empty when filters every alert, so nothing after it is reached.
	all := mustLoad(t, `[{"when": "", "action": "filter"}]`, nil)
	if got := all.Apply(`{"kind":"x"}`); got.Action != Filter || got.Rule != 0 {
		t.Fatalf("empty when: got %+v", got)
	}
}

// A template given with filter, or a filter that fails to evaluate, is not a silent fallback.
func TestFilterConfigAndEvalErrors(t *testing.T) {
	path := config(t, `[
		{"when": "", "action": "render", "template": "t.tmpl"},
		{"when": "kind=\"heartbeat\"", "action": "filter", "template": "t.tmpl"}
	]`, map[string]string{"t.tmpl": "${a}"})
	_, err := Load(path, Options{})
	if err == nil || !strings.Contains(err.Error(), "rule 2") {
		t.Fatalf("error %v does not name rule 2", err)
	}

	// A filter rule whose evaluation panics sends the alert as written and says why.
	boom := mustLoad(t, `[{"when": "kind=\"heartbeat\"", "action": "filter"}]`, nil)
	matchHook = func(match.Set, map[string]any) bool { panic("boom") }
	t.Cleanup(func() { matchHook = nil })
	got := boom.Apply(`{"kind":"heartbeat"}`)
	if got.Action != Raw || got.Rule != 0 || !strings.Contains(got.Reason, "internal error") {
		t.Fatalf("got %+v, want raw with an internal error", got)
	}
}

// A config error names the rule, counting from 1.
func TestConditionErrorNamesTheRule(t *testing.T) {
	path := config(t, `[
		{"when": "", "action": "render", "template": "t.tmpl"},
		{"when": "src=~\"[\"", "action": "render", "template": "t.tmpl"}
	]`, map[string]string{"t.tmpl": "${a}"})
	_, err := Load(path, Options{})
	if err == nil {
		t.Fatal("Load accepted an invalid regex")
	}
	if !strings.Contains(err.Error(), "rule 2") {
		t.Fatalf("error %q does not name rule 2", err)
	}
	if strings.Contains(err.Error(), "not supported") {
		t.Fatalf("error %q is the old placeholder, not a regex error", err)
	}
}

// ${_rest} lists the top-level members the template did not name, in alert order.
// ${_raw} is the line as handed to Apply. A configured location converts ts.
func TestRestRawAndTimezone(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, tmpl, line, want string
		loc                    *time.Location
		raw                    bool // an empty render falls back to the line as written
	}{
		{
			name: "rest in alert order",
			tmpl: "【告警】${kind}\n${_rest}",
			line: `{"ts":"2026-11-23T07:50:12Z","src":"my-app","kind":"verify_failed","n":2,"ok":true,"d":{"a":1,"b":"<x>"},"msg":"a.bin 校验失败"}`,
			want: "【告警】verify_failed\nts: 2026-11-23T07:50:12Z\nsrc: my-app\nn: 2\nok: true\nd: {\"a\":1,\"b\":\"<x>\"}\nmsg: a.bin 校验失败",
		},
		{
			name: "duplicate key keeps first position and last value",
			tmpl: "head\n${_rest}",
			line: `{"b":1,"a":"first","b":"last"}`,
			want: "head\nb: last\na: first",
		},
		{
			name: "empty rest drops its line",
			tmpl: "【告警】${kind}\n${_rest}\n内容：${msg}",
			line: `{"kind":"verify_failed","msg":"a.bin"}`,
			want: "【告警】verify_failed\n内容：a.bin",
		},
		{
			name: "empty rest at the end drops the line and its newline",
			tmpl: "【告警】${kind}\n${_rest}",
			line: `{"kind":"verify_failed"}`,
			want: "【告警】verify_failed",
		},
		{
			name: "empty rest as the first line drops the line and its newline",
			tmpl: "${_rest}\nmsg=${msg}",
			line: `{"msg":"x"}`,
			want: "msg=x",
		},
		{
			name: "two empty rest lines in a row drop both",
			tmpl: "${_rest}\n${_rest}\nmsg=${msg}",
			line: `{"msg":"x"}`,
			want: "msg=x",
		},
		{
			name: "empty rest lines around a kept line",
			tmpl: "${_rest}\nmsg=${msg}\n${_rest}",
			line: `{"msg":"x"}`,
			want: "msg=x",
		},
		{
			name: "a template that is only an empty rest renders empty",
			tmpl: "${_rest}",
			line: `{}`,
			want: "",
			raw:  true,
		},
		{
			name: "rest beside other text stays",
			tmpl: "其余：${_rest}。",
			line: `{"src":"my-app"}`,
			want: "其余：src: my-app。",
		},
		{
			name: "empty rest beside other text stays",
			tmpl: "其余：${_rest}。",
			line: `{}`,
			want: "其余：。",
		},
		{
			name: "nested reference excludes its top key",
			tmpl: "code=${detail.code}\n${_rest}",
			line: `{"detail":{"code":"E42","extra":1},"src":"my-app"}`,
			want: "code=E42\nsrc: my-app",
		},
		{
			name: "missing nested path still excludes its top key",
			tmpl: "x=${detail.missing}\n${_rest}",
			line: `{"detail":{"code":"E42"},"src":"my-app"}`,
			want: "x=-\nsrc: my-app",
		},
		{
			name: "raw is the line as handed to Apply",
			tmpl: "原文：${_raw}",
			line: `{"ts":"2026-11-23T07:50:12Z","src":"my-app"}`,
			want: `原文：{"ts":"2026-11-23T07:50:12Z","src":"my-app"}`,
		},
		{
			name: "raw and rest together",
			tmpl: "${_raw}\n${_rest}",
			line: `{"src":"my-app","kind":"lag"}`,
			want: "{\"src\":\"my-app\",\"kind\":\"lag\"}\nsrc: my-app\nkind: lag",
		},
		{
			name: "ts converted with a fraction",
			tmpl: "时间：${ts}",
			line: `{"ts":"2026-11-23T07:50:12.345Z"}`,
			loc:  shanghai,
			want: "时间：2026-11-23 15:50:12 +08:00",
		},
		{
			name: "ts converted without a fraction",
			tmpl: "时间：${ts}",
			line: `{"ts":"2026-11-23T07:50:12Z"}`,
			loc:  shanghai,
			want: "时间：2026-11-23 15:50:12 +08:00",
		},
		{
			name: "ts converted inside rest",
			tmpl: "${kind}\n${_rest}",
			line: `{"kind":"lag","ts":"2026-11-23T07:50:12.9+00:00"}`,
			loc:  shanghai,
			want: "lag\nts: 2026-11-23 15:50:12 +08:00",
		},
		{
			name: "unparsable ts shown as written",
			tmpl: "时间：${ts}",
			line: `{"ts":"yesterday"}`,
			loc:  shanghai,
			want: "时间：yesterday",
		},
		{
			name: "non-string ts shown as written",
			tmpl: "时间：${ts}",
			line: `{"ts":1700000000}`,
			loc:  shanghai,
			want: "时间：1700000000",
		},
		{
			name: "no timezone leaves ts as written",
			tmpl: "时间：${ts}\n${_rest}",
			line: `{"src":"my-app","ts":"2026-11-23T07:50:12.345Z"}`,
			want: "时间：2026-11-23T07:50:12.345Z\nsrc: my-app",
		},
		{
			name: "raw is not converted",
			tmpl: "${_raw}",
			line: `{"ts":"2026-11-23T07:50:12Z"}`,
			loc:  shanghai,
			want: `{"ts":"2026-11-23T07:50:12Z"}`,
		},
		{
			name: "blank line around an empty rest stays",
			tmpl: "【告警】${kind}\n\n${_rest}\n\n内容：${msg}",
			line: `{"kind":"verify_failed","msg":"a.bin"}`,
			want: "【告警】verify_failed\n\n\n内容：a.bin",
		},
		{
			name: "whitespace around a lone rest still drops the line",
			tmpl: "【告警】${kind}\n  ${_rest}  \n内容：${msg}",
			line: `{"kind":"verify_failed","msg":"a.bin"}`,
			want: "【告警】verify_failed\n内容：a.bin",
		},
		{
			name: "rest between two fields keeps both lines",
			tmpl: "【告警】${kind}\n${_rest}\n内容：${msg}",
			line: `{"kind":"verify_failed","src":"my-app","msg":"a.bin"}`,
			want: "【告警】verify_failed\nsrc: my-app\n内容：a.bin",
		},
		{
			name: "a field named like rest is not special when nested only",
			tmpl: "${_raw}\n其余 ${_rest}",
			line: `{"src":"my-app"}`,
			want: "{\"src\":\"my-app\"}\n其余 src: my-app",
		},
		{
			name: "null ts shown as written",
			tmpl: "时间：${ts}",
			line: `{"ts":null}`,
			loc:  shanghai,
			want: "时间：null",
		},
		{
			name: "offset other than Z converts",
			tmpl: "${ts}",
			line: `{"ts":"2026-11-23T07:50:12+09:00"}`,
			loc:  shanghai,
			want: "2026-11-23 06:50:12 +08:00",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := mustLoadIn(t, renderAll, map[string]string{"t.tmpl": c.tmpl}, c.loc)
			got := r.Apply(c.line)
			if c.raw {
				if got.Action != Raw || got.Reason == "" {
					t.Fatalf("got %+v, want raw with a reason", got)
				}
				return
			}
			if got.Action != Render || got.Text != c.want {
				t.Fatalf("got %+v, want render %q", got, c.want)
			}
		})
	}
}

func TestSpecialPlaceholderConfigErrors(t *testing.T) {
	cases := []struct {
		name, tmpl string
	}{
		{"nested under rest", "${_rest.x}"},
		{"nested under raw", "${_raw.x}"},
		{"unknown underscore name", "${_other}"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(config(t, renderAll, map[string]string{"t.tmpl": c.tmpl}), Options{})
			if err == nil {
				t.Fatal("Load accepted a bad placeholder")
			}
		})
	}
}

// An invalid ALERT_TZ never becomes a Location, so Load is not asked to convert
// with one. time.LoadLocation is what rejects the name, and the dispatcher calls
// it before Load and before the cursor is read.
// Load takes the location the caller already resolved. A nil location, which is
// what an unset ALERT_TZ is, leaves ts as written; an unknown name never reaches
// Load because time.LoadLocation rejects it first.
func TestNoTimezoneLeavesTimesAlone(t *testing.T) {
	r := mustLoad(t, renderAll, map[string]string{"t.tmpl": "${ts}"})
	got := r.Apply(`{"ts":"2026-11-23T07:50:12.345Z"}`)
	if got.Action != Render || got.Text != "2026-11-23T07:50:12.345Z" {
		t.Fatalf("got %+v", got)
	}
}

func TestRawRuleSendsAsWrittenAndStops(t *testing.T) {
	rules := `[{"when":"kind=\"a\"","action":"raw"},{"action":"render","template":"t.tmpl"}]`
	r := mustLoad(t, rules, map[string]string{"t.tmpl": "rendered ${kind}"})

	got := r.Apply(`{"kind":"a"}`)
	if got.Action != Raw || got.Rule != 0 || got.Reason != "" {
		t.Fatalf("kind a: got %+v, want raw by rule 0 without a reason", got)
	}
	got = r.Apply(`{"kind":"b"}`)
	if got.Action != Render || got.Text != "rendered b" {
		t.Fatalf("kind b: got %+v, want rendered by rule 1", got)
	}
}

func TestRawRuleTakesNoTemplate(t *testing.T) {
	_, err := Load(config(t, `[{"action":"raw","template":"t.tmpl"}]`, map[string]string{"t.tmpl": "x"}), Options{})
	if err == nil {
		t.Fatal("raw with a template loaded, want an error")
	}
}

func TestRuleTo(t *testing.T) {
	rules := `[{"when":"kind=\"a\"","action":"render","template":"t.tmpl","to":[2,3]},` +
		`{"when":"kind=\"b\"","action":"raw","to":[1]},{"action":"render","template":"t.tmpl"}]`
	r := mustLoad(t, rules, map[string]string{"t.tmpl": "x ${kind}"})
	if got := r.Apply(`{"kind":"a"}`); got.Action != Render || fmt.Sprint(got.To) != "[2 3]" {
		t.Fatalf("a: %+v", got)
	}
	if got := r.Apply(`{"kind":"b"}`); got.Action != Raw || fmt.Sprint(got.To) != "[1]" {
		t.Fatalf("b: %+v", got)
	}
	if got := r.Apply(`{"kind":"c"}`); got.To != nil {
		t.Fatalf("c: %+v, want no targets", got)
	}
	if got := r.Apply(`not json`); got.To != nil {
		t.Fatalf("fallback carries targets: %+v", got)
	}
	refs := r.ChannelRefs()
	if fmt.Sprint(refs) != "map[1:[2] 2:[1] 3:[1]]" {
		t.Fatalf("ChannelRefs = %v", refs)
	}
}

func TestRuleToErrors(t *testing.T) {
	ok := map[string]string{"t.tmpl": "x"}
	for _, rules := range []string{
		`[{"action":"filter","to":[1]}]`,
		`[{"action":"raw","to":[0]}]`,
		`[{"action":"raw","to":[2,2]}]`,
	} {
		if _, err := Load(config(t, rules, ok), Options{}); err == nil {
			t.Errorf("%s loaded", rules)
		}
	}
}
