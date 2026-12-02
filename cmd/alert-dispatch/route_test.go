package main

import (
	"reflect"
	"strings"
	"testing"

	"standeside-alert/internal/channel"
)

// Stubs for channel instances: an id, and the record and phone markers.
type personAt struct {
	person
	id int
}

func (p *personAt) InstanceID() int { return p.id }

type hookAt struct {
	stub
	id int
}

func (h *hookAt) InstanceID() int { return h.id }

type recorder struct{ stub }

func (*recorder) KeepsRecord() {}

type caller struct{ stub }

func (*caller) PlacesCall() {}

// A rule with "to" sends only to those instances, the file channel and phone
// calls aside; an alert no rule picks goes to every channel.
func TestRuleSendsToChosenInstances(t *testing.T) {
	p1 := &personAt{person{stub{name: "feishu:1"}}, 1}
	p2 := &personAt{person{stub{name: "feishu:2"}}, 2}
	h3 := &hookAt{stub{name: "webhook:3"}, 3}
	rec := &recorder{stub{name: "file:4"}}
	call := &caller{stub{name: "aliyunvoice"}}
	_, st := setup(t, 10)
	chans = []channel.Channel{p1, p2, h3, rec, call}
	loadRulesJSON(t, `[
		{"when":"kind=\"a\"","action":"render","template":"t.tmpl","to":[2]},
		{"when":"kind=\"b\"","action":"raw","to":[3]}
	]`, map[string]string{"t.tmpl": "R ${kind}"})

	a, b, c := `{"kind":"a"}`, `{"kind":"b"}`, `{"kind":"c"}`
	deliver(st, a)
	deliver(st, b)
	deliver(st, c)

	check := func(name string, got, want []string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s got %q, want %q", name, got, want)
		}
	}
	check("feishu:1", p1.got, []string{c})
	check("feishu:2", p2.got, []string{"R a", c})
	check("webhook:3", h3.got, []string{b, c})
	check("file", rec.got, []string{a, b, c})
	check("voice", call.got, []string{a, b, c})
}

// A rule naming an id ALERT_CHANNEL does not have is a config error at start.
func TestRuleTargetsMustExist(t *testing.T) {
	_, _ = setup(t, 10)
	chans = []channel.Channel{&hookAt{stub{name: "webhook:3"}, 3}}
	loadRulesJSON(t, `[{"action":"raw","to":[3]}]`, nil)
	if err := checkRuleTargets(); err != nil {
		t.Fatalf("existing id: %v", err)
	}
	loadRulesJSON(t, `[{"action":"raw","to":[3]},{"when":"kind=\"x\"","action":"raw","to":[5]}]`, nil)
	err := checkRuleTargets()
	if err == nil || !strings.Contains(err.Error(), "5") || !strings.Contains(err.Error(), "rule 2") {
		t.Fatalf("missing id: %v", err)
	}
}

func TestPreviewShowsTargets(t *testing.T) {
	setup(t, 10)
	loadRulesJSON(t, `[{"when":"kind=\"a\"","action":"raw","to":[2,3]}]`, nil)
	var b strings.Builder
	writePreview(&b, previewOf(`{"kind":"a"}`, rules, 4000))
	if !strings.Contains(b.String(), "\nto: 2,3\n") {
		t.Fatalf("preview:\n%s", b.String())
	}
	b.Reset()
	writePreview(&b, previewOf(`{"kind":"b"}`, rules, 4000))
	if strings.Contains(b.String(), "to:") {
		t.Fatalf("unmatched preview names targets:\n%s", b.String())
	}
}
