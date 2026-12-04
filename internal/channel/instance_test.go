package channel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseEntries(t *testing.T) {
	got, err := ParseEntries(" Feishu:1, feishu:2 ,email,email, webhook:7")
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{{"feishu", 1}, {"feishu", 2}, {"email", 0}, {"webhook", 7}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	for _, bad := range []string{"feishu:0", "feishu:x", "feishu:1,email:1", "nope:3", "nope"} {
		if _, err := ParseEntries(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// Each instance reads its own variables with the _<id> suffix and does not fall
// back to the bare name or to another instance; a shared variable such as
// ALERT_HTTP_TIMEOUT falls back to the bare name.
func TestInstancesReadTheirOwnVariables(t *testing.T) {
	hits := map[string]string{}
	srv := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			hits[name] = string(b)
		}))
	}
	a, b := srv("a"), srv("b")
	defer a.Close()
	defer b.Close()

	list, err := Get(Env{
		"ALERT_CHANNEL":       "webhook:1,webhook:2",
		"ALERT_WEBHOOK_URL":   "http://bare.invalid",
		"ALERT_WEBHOOK_URL_1": a.URL,
		"ALERT_WEBHOOK_URL_2": b.URL,
		"ALERT_HTTP_TIMEOUT":  "3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name() != "webhook:1" || list[1].Name() != "webhook:2" {
		t.Fatalf("list = %v", list)
	}
	if ID(list[0]) != 1 || ID(list[1]) != 2 {
		t.Fatalf("ids %d %d", ID(list[0]), ID(list[1]))
	}
	for i, c := range list {
		if err := c.Send("hello " + string(rune('1'+i))); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(hits["a"], "hello 1") || !strings.Contains(hits["b"], "hello 2") {
		t.Fatalf("hits = %v", hits)
	}
	if got := list[0].(*Webhook).timeout().Seconds(); got != 3 {
		t.Fatalf("shared timeout = %v, want 3", got)
	}

	// No bare fallback for an instance's own variable.
	list, _ = Get(Env{"ALERT_CHANNEL": "feishu:3", "ALERT_FEISHU_WEBHOOK": "tok"})
	err = list[0].Send("x")
	if err == nil || !strings.Contains(err.Error(), "ALERT_FEISHU_WEBHOOK_3") {
		t.Fatalf("send without own webhook: %v", err)
	}
}

func TestBareEntryHasNoID(t *testing.T) {
	c := mustGet(t, Env{"ALERT_CHANNEL": "webhook", "ALERT_WEBHOOK_URL": "http://x.invalid"})
	if c.Name() != "webhook" || ID(c) != 0 {
		t.Fatalf("name %q id %d", c.Name(), ID(c))
	}
}

func TestPlacesCallsByInstance(t *testing.T) {
	file := &File{base{name: "file:1", id: 1}}
	hook := &Webhook{base{name: "webhook:2", id: 2}}
	voice := &AliyunVoice{base{name: "aliyunvoice:3", id: 3}}
	if PlacesCalls(file) || PlacesCalls(hook) || !PlacesCalls(voice) {
		t.Fatal("PlacesCalls wrong")
	}
	if ID(file) != 1 || ID(hook) != 2 || ID(voice) != 3 {
		t.Fatal("instance ids lost")
	}
}
