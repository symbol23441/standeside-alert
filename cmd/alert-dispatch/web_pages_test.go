package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newWebFiles is a --web server with an env file and an aggregates path.
func newWebFiles(t *testing.T, env string) (webEnv, string, string) {
	t.Helper()
	e := newWeb(t, `[]`)
	envPath := filepath.Join(e.dir, "alert-dispatch.env")
	if err := os.WriteFile(envPath, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALERT_ENV_FILE", envPath)
	for _, s := range settings {
		t.Setenv(s.Key, "")
	}
	old := cfg.aggFile
	t.Cleanup(func() { cfg.aggFile = old })
	cfg.aggFile = filepath.Join(e.dir, "aggregates.json")
	return e, envPath, cfg.aggFile
}

func TestSettingsGetAndPut(t *testing.T) {
	e, envPath, _ := newWebFiles(t, "# ==== Sending ====\n#ALERT_BATCH_MAX=500\nALERT_CHANNEL=file\n")
	rec := e.do(t, http.MethodGet, "/api/settings", "")
	if rec.Code != 200 {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	var view settingsView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Items) != len(settings) || len(view.Fixed) == 0 {
		t.Fatalf("items %d fixed %d", len(view.Items), len(view.Fixed))
	}
	for _, s := range view.Items {
		if s.Value != "" {
			t.Fatalf("%s has value %q in a file that sets none", s.Key, s.Value)
		}
	}

	rec = e.do(t, http.MethodPut, "/api/settings", `{"values":{"ALERT_BATCH_MAX":"200","ALERT_TZ":"Asia/Shanghai"}}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	got, _ := os.ReadFile(envPath)
	want := "# ==== Sending ====\n#ALERT_BATCH_MAX=500\nALERT_BATCH_MAX=200\nALERT_CHANNEL=file\nALERT_TZ=Asia/Shanghai\n"
	if string(got) != want {
		t.Fatalf("env file\n%s\nwant\n%s", got, want)
	}
	if cfg.batchMax != 200 {
		t.Fatalf("running config not refreshed: batchMax %d", cfg.batchMax)
	}

	// Emptying a value removes the line; the commented default stays.
	rec = e.do(t, http.MethodPut, "/api/settings", `{"values":{"ALERT_BATCH_MAX":"","ALERT_TZ":""}}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("PUT clear: %d %s", rec.Code, rec.Body)
	}
	got, _ = os.ReadFile(envPath)
	if string(got) != "# ==== Sending ====\n#ALERT_BATCH_MAX=500\nALERT_CHANNEL=file\n" {
		t.Fatalf("after clearing\n%s", got)
	}
}

func TestSettingsPutRejects(t *testing.T) {
	e, envPath, _ := newWebFiles(t, "ALERT_CHANNEL=file\n")
	for _, body := range []string{
		`{"values":{"ALERT_BATCH_MAX":"many"}}`,
		`{"values":{"ALERT_BATCH_MAX":"-1"}}`,
		`{"values":{"ALERT_ROTATE":"yes"}}`,
		`{"values":{"ALERT_TZ":"Not/AZone"}}`,
		`{"values":{"ALERT_CHANNEL":"feishu"}}`,
		`{"values":{"ALERT_WEB_TOKEN":"x"}}`,
		`not json`,
	} {
		if rec := e.do(t, http.MethodPut, "/api/settings", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
	if got, _ := os.ReadFile(envPath); string(got) != "ALERT_CHANNEL=file\n" {
		t.Fatalf("a rejected save wrote the file:\n%s", got)
	}
}

func TestSettingsNeedEnvFile(t *testing.T) {
	e := newWeb(t, `[]`)
	t.Setenv("ALERT_ENV_FILE", "")
	if rec := e.do(t, http.MethodGet, "/api/settings", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET without an env file: %d", rec.Code)
	}
}

func TestAggregatesGetPut(t *testing.T) {
	e, _, aggPath := newWebFiles(t, "")
	rec := e.do(t, http.MethodGet, "/api/aggregates", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("GET with no file: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(aggPath); err == nil {
		t.Fatal("GET created the file")
	}

	bad := `[{"type":"count","name":"a"}]`
	if rec := e.do(t, http.MethodPut, "/api/aggregates", bad); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT bad: %d", rec.Code)
	}
	if _, err := os.Stat(aggPath); err == nil {
		t.Fatal("a rejected save created the file")
	}

	good := `[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":3}]`
	if rec := e.do(t, http.MethodPut, "/api/aggregates", good); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, http.MethodGet, "/api/aggregates", "")
	var back []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &back); err != nil || len(back) != 1 || back[0]["name"] != "burst" {
		t.Fatalf("read back: %v %s", err, rec.Body)
	}

	cfg.aggFile = ""
	if rec := e.do(t, http.MethodGet, "/api/aggregates", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET with no path: %d", rec.Code)
	}
}

func TestAggregatesTest(t *testing.T) {
	e, _, aggPath := newWebFiles(t, "")
	req := map[string]any{
		"rules": json.RawMessage(`[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":2,"original":"drop"}]`),
		"alerts": `{"ts":"2026-12-04T05:00:00Z","kind":"f"}` + "\n" +
			`{"ts":"2026-12-04T05:01:00Z","kind":"f"}` + "\n",
	}
	body, _ := json.Marshal(req)
	rec := e.do(t, http.MethodPost, "/api/aggregates/test", string(body))
	if rec.Code != 200 {
		t.Fatalf("test: %d %s", rec.Code, rec.Body)
	}
	out := rec.Body.String()
	for _, want := range []string{"line 1: dropped by burst", "derived by burst", `"kind":"agg_window_burst_alert"`, "2 line(s), 0 kept, 2 dropped, 1 derived"} {
		if !strings.Contains(out, want) {
			t.Errorf("output has no %q:\n%s", want, out)
		}
	}
	// Nothing is saved, and the borrowed package variables are given back.
	if _, err := os.Stat(aggPath); err == nil {
		t.Fatal("a test saved the rules")
	}
	if aggs != nil {
		t.Fatal("aggs left set after a test")
	}

	req["rules"] = json.RawMessage(`[{"type":"nope","name":"a"}]`)
	body, _ = json.Marshal(req)
	if rec := e.do(t, http.MethodPost, "/api/aggregates/test", string(body)); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad rules: %d", rec.Code)
	}
}
