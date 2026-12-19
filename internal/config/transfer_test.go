package config

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"standeside-alert/internal/channel"
	"standeside-alert/internal/postproc"
)

// noEnv is a getenv for the tests that must not depend on the process
// environment: nothing overrides a channel's config.
func noEnv(string) string { return "" }

// seedSet fills s with a set worth moving: two channels (one with a secret,
// one whose URL carries userinfo), a rule that renders through a template,
// the template, and one aggregate rule.
func seedSet(t *testing.T, s *Store) {
	t.Helper()
	next := s.Current().Clone()
	next.Channels = []Channel{
		{ID: 1, Name: "值班飞书", Type: "feishu", Config: map[string]string{
			"ALERT_FEISHU_WEBHOOK": "https://open.feishu.cn/open-apis/bot/hook/00000000-0000",
			"ALERT_FEISHU_SECRET":  "s3cret-signing-key",
		}},
		{ID: 2, Name: "中转", Type: "webhook", Config: map[string]string{
			"ALERT_WEBHOOK_URL": "https://user:pass@example.com/hook",
		}},
	}
	next.NextID = 3
	next.Rules = []postproc.RuleEntry{{When: `kind="down"`, Action: "render", Template: "down.tmpl", To: []int{1}}}
	next.Templates = map[string]string{"down.tmpl": "告警 ${kind}\n"}
	next.Aggregates = []byte("[{\"type\":\"window_burst\",\"name\":\"burst\",\"when\":\"kind=\\\"down\\\"\",\"window\":\"5m\",\"threshold\":3}]\n")
	if err := s.Save(next, "", "seed"); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// zipNames lists an archive's entry names.
func zipNames(t *testing.T, data []byte) []string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	return names
}

// zipEntry is one archive entry's contents. Entries are deflated, so tests
// must read them back rather than search the archive bytes.
func zipEntry(t *testing.T, data []byte, name string) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			b, err := io.ReadAll(rc)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
	}
	t.Fatalf("no entry %s in the archive", name)
	return ""
}

func hasAll(haystack string, needles ...string) bool {
	for _, n := range needles {
		if !strings.Contains(haystack, n) {
			return false
		}
	}
	return true
}

// buildArchiveBytes is a test-side ZIP writer, for archives that should be
// rejected: entries are written in name order, values as given.
func buildArchiveBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entries[n])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A full export is the whole set: the manifest, the four files, the
// templates — and the credentials, because that is what 完整 means and what
// the page has to warn about.
func TestExportFull(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	seedSet(t, s)

	data, err := s.ExportArchive(false)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	names := zipNames(t, data)
	for _, want := range []string{manifestName, settingsName, channelsName, rulesName, aggregatesName, "templates/down.tmpl"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Errorf("archive is missing %s; has %v", want, names)
		}
	}
	raw := zipEntry(t, data, channelsName)
	if !hasAll(raw, "s3cret-signing-key", "值班飞书", "00000000-0000") {
		t.Errorf("channels.json in the archive = %q", raw)
	}
	if !hasAll(zipEntry(t, data, rulesName), "down.tmpl") ||
		!hasAll(zipEntry(t, data, aggregatesName), "burst") ||
		!hasAll(zipEntry(t, data, "templates/down.tmpl"), "告警 ${kind}") {
		t.Error("full export lost part of the set")
	}
	zr, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	var man transferManifest
	for _, f := range zr.File {
		if f.Name == manifestName {
			rc, _ := f.Open()
			if err := json.NewDecoder(rc).Decode(&man); err != nil {
				t.Fatalf("manifest: %v", err)
			}
			rc.Close()
		}
	}
	if man.Format != TransferFormat || man.Redacted || man.App != transferApp || man.ExportedAt.IsZero() {
		t.Errorf("manifest = %+v", man)
	}
}

// A redacted export keeps the shape and drops the credentials: the Secret
// values, the webhook URL and exec command that carry them without being
// declared Secret, the settings' web_token, and the userinfo of the URLs
// that stay. Every entry of the archive is searched, not only channels.json.
func TestExportRedacted(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	seedSet(t, s)
	next := s.Current().Clone()
	token := "tok-123"
	next.Settings.WebToken = &token
	if err := s.Save(next, "", "add token"); err != nil {
		t.Fatal(err)
	}

	data, err := s.ExportArchive(true)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	for _, secret := range []string{"s3cret-signing-key", "user:pass", "tok-123", "00000000-0000", "https://example.com/hook"} {
		for _, entry := range zipNames(t, data) {
			if strings.Contains(zipEntry(t, data, entry), secret) {
				t.Errorf("redacted export still contains %q, in %s", secret, entry)
			}
		}
	}
	if !hasAll(zipEntry(t, data, channelsName), "值班飞书", "中转") ||
		!hasAll(zipEntry(t, data, rulesName), "down.tmpl") ||
		!hasAll(zipEntry(t, data, "templates/down.tmpl"), "告警 ${kind}") {
		t.Error("redacted export lost the set's shape")
	}
}

// Importing a full archive into a fresh directory reproduces the set: the
// instances, their ids, the counter, the rules, the template, the aggregate
// rule — and a second import with a stale digest is refused.
func TestImportRoundTrip(t *testing.T) {
	src := mustOpen(t, t.TempDir())
	seedSet(t, src)
	archive, err := src.ExportArchive(false)
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	dst := mustOpen(t, t.TempDir())
	report, err := dst.Import(archive, "", noEnv)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(report.Affected) != 0 || report.Redacted || len(report.Disabled) != 0 {
		t.Errorf("report = %+v", report)
	}
	snap := dst.Current()
	if len(snap.Channels) != 2 || snap.NextID != 3 {
		t.Errorf("channels = %+v nextID = %d", snap.Channels, snap.NextID)
	}
	c, ok := snap.Channel(1)
	if !ok || c.Type != "feishu" || c.Config["ALERT_FEISHU_SECRET"] != "s3cret-signing-key" {
		t.Errorf("channel 1 = %+v ok=%v", c, ok)
	}
	if len(snap.Rules) != 1 || snap.Rules[0].Template != "down.tmpl" {
		t.Errorf("rules = %+v", snap.Rules)
	}
	if snap.Templates["down.tmpl"] != "告警 ${kind}\n" {
		t.Errorf("template = %q", snap.Templates["down.tmpl"])
	}
	if !strings.Contains(string(snap.Aggregates), "burst") {
		t.Errorf("aggregates = %s", snap.Aggregates)
	}

	if _, err = dst.Import(archive, "stale", noEnv); err == nil || !strings.Contains(err.Error(), "config changed") {
		t.Errorf("stale import = %v, want a conflict", err)
	}
}

// Importing a sanitized archive disables the channels whose required
// credentials are gone — both of them here, the feishu instance whose
// webhook and signing secret were dropped and the generic webhook whose
// URL was dropped whole — and still imports as a whole.
func TestImportRedactedDisables(t *testing.T) {
	src := mustOpen(t, t.TempDir())
	seedSet(t, src)
	archive, err := src.ExportArchive(true)
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	dst := mustOpen(t, t.TempDir())
	preview, err := dst.ImportPreview(archive, noEnv)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !preview.Redacted || len(preview.MissingCredentials) != 2 {
		t.Fatalf("preview = %+v", preview)
	}
	if mc := preview.MissingCredentials[0]; mc.ID != 1 || mc.Type != "feishu" || !mc.Disable ||
		len(mc.Missing) != 1 || mc.Missing[0] != "ALERT_FEISHU_WEBHOOK" {
		t.Errorf("missing credentials[0] = %+v", mc)
	}
	if mc := preview.MissingCredentials[1]; mc.ID != 2 || mc.Type != "webhook" || !mc.Disable ||
		len(mc.Missing) != 1 || mc.Missing[0] != "ALERT_WEBHOOK_URL" {
		t.Errorf("missing credentials[1] = %+v", mc)
	}
	report, err := dst.Import(archive, "", noEnv)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(report.Disabled) != 2 || report.Disabled[0].ID != 1 || report.Disabled[1].ID != 2 {
		t.Fatalf("disabled = %+v", report.Disabled)
	}
	c, _ := dst.Current().Channel(1)
	if c.IsEnabled() {
		t.Error("channel 1 should have been imported disabled")
	}
	if c.Config["ALERT_FEISHU_SECRET"] != "" || c.Config["ALERT_FEISHU_WEBHOOK"] != "" {
		t.Errorf("a credential survived the redaction: %+v", c.Config)
	}
	c2, _ := dst.Current().Channel(2)
	if c2.IsEnabled() || c2.Config["ALERT_WEBHOOK_URL"] != "" {
		t.Errorf("channel 2 = %+v", c2)
	}
}

// ImportPreview counts and diffs without writing: what the package holds,
// what of the set in use it would change, and that nothing moves on disk.
func TestImportPreview(t *testing.T) {
	dst := mustOpen(t, t.TempDir())
	seedSet(t, dst) // channels 1 feishu, 2 webhook

	// The package: channel 1 exactly as it is now, channel 2 with another
	// target, channel 3 gone, a new ntfy instance.
	src := mustOpen(t, t.TempDir())
	next := src.Current().Clone()
	next.Channels = []Channel{
		{ID: 1, Name: "值班飞书", Type: "feishu", Config: map[string]string{
			"ALERT_FEISHU_WEBHOOK": "https://open.feishu.cn/open-apis/bot/hook/00000000-0000",
			"ALERT_FEISHU_SECRET":  "s3cret-signing-key",
		}},
		{ID: 2, Name: "中转", Type: "webhook", Config: map[string]string{
			"ALERT_WEBHOOK_URL": "https://elsewhere.example.com/hook",
		}},
		{ID: 4, Name: "推送", Type: "ntfy", Config: map[string]string{"ALERT_NTFY_TOPIC": "ops"}},
	}
	next.NextID = 5
	next.Rules = []postproc.RuleEntry{}
	next.Templates = map[string]string{}
	next.Aggregates = []byte("[]\n")
	if err := src.Save(next, "", "shape the package"); err != nil {
		t.Fatal(err)
	}
	archive, err := src.ExportArchive(false)
	if err != nil {
		t.Fatal(err)
	}

	p, err := dst.ImportPreview(archive, noEnv)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if p.Channels != 3 || p.Rules != 0 || p.Templates != 0 || p.Aggregates != 0 {
		t.Errorf("counts = %+v", p)
	}
	if len(p.Affected) != 1 {
		t.Fatalf("affected = %+v", p.Affected)
	}
	if p.Affected[0].ID != 2 || p.Affected[0].Kind != "changed" {
		t.Errorf("affected[0] = %+v", p.Affected[0])
	}
	if len(p.AggregatesReset) != 1 || p.AggregatesReset[0] != "burst" {
		t.Errorf("aggregates reset = %v, want [burst]", p.AggregatesReset)
	}
	if len(p.MissingCredentials) != 0 || p.Redacted {
		t.Errorf("missing credentials = %+v redacted = %v", p.MissingCredentials, p.Redacted)
	}
	// Nothing was written.
	if len(dst.Current().Channels) != 2 {
		t.Errorf("preview wrote something: channels = %+v", dst.Current().Channels)
	}
}

// DiffChannels by hand: a parameter change or a removal counts, a rename or
// an enabled flip does not.
func TestDiffChannels(t *testing.T) {
	off := false
	cur := []Channel{
		{ID: 1, Name: "a", Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "http://x", "EXTRA": "1"}},
		{ID: 2, Name: "b", Type: "file"},
		{ID: 3, Name: "c", Type: "ntfy", Config: map[string]string{"ALERT_NTFY_TOPIC": "t"}},
		{ID: 4, Name: "d", Type: "email"},
	}
	next := []Channel{
		{ID: 1, Name: "a", Type: "webhook", Config: map[string]string{"ALERT_WEBHOOK_URL": "http://x", "EXTRA": "1"}},
		{ID: 2, Name: "b!", Type: "file", Enabled: &off},                                      // renamed and disabled
		{ID: 3, Name: "c", Type: "ntfy", Config: map[string]string{"ALERT_NTFY_TOPIC": "t2"}}, // changed
		{ID: 5, Name: "e", Type: "file"},                                                      // new
	}
	got := DiffChannels(cur, next)
	if len(got) != 2 {
		t.Fatalf("diff = %+v", got)
	}
	if got[0].ID != 3 || got[0].Kind != "changed" || got[0].Name != "c" {
		t.Errorf("diff[0] = %+v", got[0])
	}
	if got[1].ID != 4 || got[1].Kind != "removed" {
		t.Errorf("diff[1] = %+v", got[1])
	}
	if diff := DiffChannels(cur, cur); len(diff) != 0 {
		t.Errorf("identical sets differ: %+v", diff)
	}
}

// DiffAggregates: a definition change under the same name resets, a removal
// resets, a pure addition does not, a rename is removal plus addition, and
// whitespace alone changes nothing.
func TestDiffAggregates(t *testing.T) {
	cur := []byte("[{\"type\":\"window_burst\",\"name\":\"a\",\"when\":\"kind=\\\"x\\\"\",\"window\":\"5m\",\"threshold\":3}," +
		"{\"type\":\"window_count\",\"name\":\"b\",\"when\":\"kind=\\\"y\\\"\",\"every\":\"10m\"}]\n")
	next := []byte("[\n  {\"type\": \"window_burst\", \"name\": \"a\", \"when\": \"kind=\\\"x\\\"\", \"window\": \"5m\", \"threshold\": 5},\n" +
		"  {\"type\": \"pair\", \"name\": \"c\", \"open\": \"kind=\\\"o\\\"\", \"close\": \"kind=\\\"c\\\"\", \"key\": \"k\", \"within\": \"30s\"}\n]\n")
	got := DiffAggregates(cur, next)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("diff = %v, want [a b]", got)
	}
	// Same definitions, different whitespace: only b is gone.
	pretty := []byte("[\n  {\"type\": \"window_burst\", \"name\": \"a\", \"when\": \"kind=\\\"x\\\"\", \"window\": \"5m\", \"threshold\": 3}\n]\n")
	if got := DiffAggregates(cur, pretty); len(got) != 1 || got[0] != "b" {
		t.Errorf("whitespace diff = %v, want [b]", got)
	}
	// A rename with the same definition: the old name is gone, the new one
	// is new — both reset.
	renamed := []byte("[{\"type\":\"window_burst\",\"name\":\"z\",\"when\":\"kind=\\\"x\\\"\",\"window\":\"5m\",\"threshold\":3}]\n")
	got = DiffAggregates(cur, renamed)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("rename diff = %v, want [a b]", got)
	}
	if got := DiffAggregates(cur, cur); len(got) != 0 {
		t.Errorf("identical arrays differ: %v", got)
	}
}

// An archive that is not ours is refused, with the reason naming the entry:
// not a ZIP, unexpected names, path traversal, duplicates, no manifest, a
// future format. A set that does not validate is refused by the preview and
// the import alike, and nothing is written.
func TestImportRejects(t *testing.T) {
	dst := mustOpen(t, t.TempDir())
	manifest := `{"format":1,"app":"alert","exported_at":"2026-01-01T00:00:00Z","redacted":false}`
	fullSet := func(extra map[string]string) map[string]string {
		m := map[string]string{
			manifestName:   manifest,
			settingsName:   "{}\n",
			channelsName:   "{\"next_id\":1,\"channels\":[]}\n",
			rulesName:      "[]\n",
			aggregatesName: "[]\n",
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"empty", nil, "empty"},
		{"not a zip", []byte("this is not a zip file at all, just bytes"), "not a readable ZIP"},
		{"no manifest", buildArchiveBytes(t, map[string]string{
			settingsName: "{}\n", channelsName: "{\"next_id\":1,\"channels\":[]}\n", rulesName: "[]\n", aggregatesName: "[]\n",
		}), "no transfer.json"},
		{"future format", buildArchiveBytes(t, map[string]string{
			manifestName: `{"format":2}`,
			settingsName: "{}\n", channelsName: "{\"next_id\":1,\"channels\":[]}\n", rulesName: "[]\n", aggregatesName: "[]\n",
		}), "format 2"},
		{"unexpected file", buildArchiveBytes(t, fullSet(map[string]string{"README": "hello"})), `unexpected file "README"`},
		{"traversal", buildArchiveBytes(t, fullSet(map[string]string{"templates/../../evil.tmpl": "x"})), "not a valid template file name"},
		{"traversal out of the set", buildArchiveBytes(t, fullSet(map[string]string{"../evil.json": "{}"})), `unexpected file "../evil.json"`},
		{"absolute name", buildArchiveBytes(t, fullSet(map[string]string{"/etc/alerts/evil.json": "{}"})), `unexpected file "/etc/alerts/evil.json"`},
		{"backslash name", buildArchiveBytes(t, fullSet(map[string]string{`templates\..\evil.tmpl`: "x"})), `unexpected file`},
		{"deep traversal", buildArchiveBytes(t, fullSet(map[string]string{"templates/a/../../../evil.tmpl": "x"})), "not a valid template file name"},
		{"bad template name", buildArchiveBytes(t, fullSet(map[string]string{"templates/a/b.tmpl": "x"})), "not a valid template file name"},
		{"missing aggregates", buildArchiveBytes(t, map[string]string{
			manifestName: manifest, settingsName: "{}\n", channelsName: "{\"next_id\":1,\"channels\":[]}\n", rulesName: "[]\n",
		}), "aggregates.json"},
		{"unknown manifest field", buildArchiveBytes(t, map[string]string{
			manifestName: `{"format":1,"surprise":true}`,
			settingsName: "{}\n", channelsName: "{\"next_id\":1,\"channels\":[]}\n", rulesName: "[]\n", aggregatesName: "[]\n",
		}), "transfer.json"},
	}
	for _, c := range cases {
		_, _, err := readArchive(c.data)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", c.name, err, c.want)
		}
	}

	// Two entries with one name.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i := 0; i < 2; i++ {
		w, _ := zw.Create(manifestName)
		w.Write([]byte(manifest))
	}
	zw.Close()
	if _, _, err := readArchive(buf.Bytes()); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("duplicate entry: err = %v", err)
	}

	// A set that does not validate: a rule naming a channel the package
	// does not have. The preview refuses it, the import refuses it, and
	// the store is untouched.
	data := buildArchiveBytes(t, map[string]string{
		manifestName:   manifest,
		settingsName:   "{}\n",
		channelsName:   "{\"next_id\":1,\"channels\":[]}\n",
		rulesName:      "[{\"when\":\"kind=\\\"x\\\"\",\"action\":\"raw\",\"to\":[7]}]\n",
		aggregatesName: "[]\n",
	})
	if _, err := dst.ImportPreview(data, noEnv); err == nil || !strings.Contains(err.Error(), "channel 7") {
		t.Errorf("preview of an invalid set: err = %v", err)
	}
	if _, err := dst.Import(data, "", noEnv); err == nil || !strings.Contains(err.Error(), "channel 7") {
		t.Errorf("import of an invalid set: err = %v", err)
	}
	if len(dst.Current().Channels) != 0 {
		t.Error("a refused import changed the store")
	}

	// Malformed aggregates.json inside the package: reported by the
	// preview, which is where a page would show it.
	data = buildArchiveBytes(t, map[string]string{
		manifestName: manifest, settingsName: "{}\n",
		channelsName: "{\"next_id\":1,\"channels\":[]}\n", rulesName: "[]\n",
		aggregatesName: "not json",
	})
	if _, err := dst.ImportPreview(data, noEnv); err == nil || !strings.Contains(err.Error(), "aggregates.json") {
		t.Errorf("bad aggregates: err = %v", err)
	}
}

// Restoring: the preview says what the version would change, the restore
// puts it back and reports the same impact, and the set that was there is
// itself kept as a version first.
func TestRestorePreviewAndImpact(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	seedSet(t, s)

	// Change channel 2's target: the previous set becomes a version.
	next := s.Current().Clone()
	for i := range next.Channels {
		if next.Channels[i].ID == 2 {
			next.Channels[i].Config = map[string]string{"ALERT_WEBHOOK_URL": "https://elsewhere.example.com/hook"}
		}
	}
	// Change channel 2's target: the set that was there becomes a version
	// whose meta summary names the change.
	if err := s.Save(next, s.Digest(), "move channel 2"); err != nil {
		t.Fatal(err)
	}
	bs, err := s.Backups()
	if err != nil || len(bs) == 0 {
		t.Fatalf("backups = %+v err = %v", bs, err)
	}
	// The newest version holds the seed set; its summary names what made it
	// a previous version.
	name := bs[0].Name
	if bs[0].Summary != "move channel 2" {
		t.Fatalf("newest backup = %+v, want the move summary", bs[0])
	}

	p, err := s.RestorePreview(name)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if p.Name != name || p.Summary != "move channel 2" || p.Channels != 2 || p.Time.IsZero() {
		t.Errorf("preview = %+v", p)
	}
	if len(p.Affected) != 1 || p.Affected[0].ID != 2 || p.Affected[0].Kind != "changed" {
		t.Errorf("affected = %+v", p.Affected)
	}
	// Previewing wrote nothing.
	if got, _ := s.Current().Channel(2); got.Config["ALERT_WEBHOOK_URL"] != "https://elsewhere.example.com/hook" {
		t.Fatal("preview wrote something")
	}

	affected, reset, err := s.RestoreWithImpact(name, s.Digest())
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if len(affected) != 1 || affected[0].ID != 2 || len(reset) != 0 {
		t.Errorf("impact = %+v reset = %v", affected, reset)
	}
	if got, _ := s.Current().Channel(2); got.Config["ALERT_WEBHOOK_URL"] != "https://user:pass@example.com/hook" {
		t.Errorf("restored channel 2 = %+v", got)
	}
	// The restore backed the set it replaced up first.
	bs, err = s.Backups()
	if err != nil || len(bs) != 3 || bs[0].Summary != "before restoring "+name {
		t.Errorf("backups after restore = %+v err = %v", bs, err)
	}
	// A stale digest is refused, like a save.
	if _, _, err := s.RestoreWithImpact(bs[1].Name, "stale"); err == nil {
		t.Error("stale restore accepted")
	}
	// A name that is not a backup's is refused, and so is a missing one.
	if _, err := s.RestorePreview("../settings"); err == nil {
		t.Error("traversal backup name accepted")
	}
	if _, _, err := s.RestoreWithImpact("99990101T000000", s.Digest()); err == nil {
		t.Error("missing backup restored")
	}
}

// ExportArchive reads the files on disk: an edit that has not been reloaded
// still exports, because the archive is a picture of the directory, not of
// the store's last snapshot.
func TestExportSeesDisk(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if err := os.WriteFile(filepath.Join(dir, settingsName), []byte("{\"tz\":\"Asia/Shanghai\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := s.ExportArchive(false)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if !strings.Contains(zipEntry(t, data, settingsName), "Asia/Shanghai") {
		t.Error("export did not see the file on disk")
	}
}

// markerChannels builds one instance of every declared channel type, with a
// unique fake marker in every value redaction must drop — the Secret values,
// the webhook URL, the exec command — and an inert fill value in every other
// declared variable, so the redacted archive has plenty of shape to keep.
func markerChannels(t *testing.T) []Channel {
	t.Helper()
	var out []Channel
	id := 0
	for _, g := range channel.Groups {
		for _, typ := range g.Channels {
			id++
			vars, ok := channel.Vars(typ)
			if !ok {
				t.Fatalf("no declaration for channel type %q", typ)
			}
			cfg := map[string]string{}
			for _, v := range vars {
				if v.Internal {
					continue
				}
				if v.Secret || droppedVars[v.Name] {
					cfg[v.Name] = "MARKER-" + typ + "-" + v.Name
					continue
				}
				cfg[v.Name] = "fill-" + v.Name
			}
			out = append(out, Channel{ID: id, Name: "渠道-" + typ, Type: typ, Config: cfg})
		}
	}
	return out
}

// The cross-channel check: one instance of every channel type, each Secret
// value, webhook URL and exec command carrying a unique fake marker, plus
// the settings' web_token. The full export must hold all of them (完整 means
// the credentials travel); the redacted export must hold none of them — in
// any of its files — and its file set must be exactly the flat layout an
// import accepts. Importing the redacted archive then succeeds with the
// channels whose required credentials were dropped disabled and the rest on.
func TestExportRedactedAllChannels(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	channels := markerChannels(t)
	next := s.Current().Clone()
	next.Channels = channels
	next.NextID = len(channels) + 1
	next.Rules = []postproc.RuleEntry{{When: `kind="down"`, Action: "render", Template: "all.tmpl", To: []int{1}}}
	next.Templates = map[string]string{"all.tmpl": "告警 ${kind}\n"}
	next.Aggregates = []byte("[]\n")
	if err := s.Save(next, "", "seed every channel"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	token := "MARKER-settings-web_token"
	next.Settings.WebToken = &token
	if err := s.Save(next, s.Digest(), "add web token"); err != nil {
		t.Fatal(err)
	}

	// The full export holds every marker: nothing was dropped from the set
	// that produced it.
	full, err := s.ExportArchive(false)
	if err != nil {
		t.Fatalf("full export: %v", err)
	}
	fullChannels := zipEntry(t, full, channelsName)
	for _, c := range channels {
		for _, v := range c.Config {
			if strings.HasPrefix(v, "MARKER-") && !strings.Contains(fullChannels, v) {
				t.Errorf("full export lost marker %q", v)
			}
		}
	}
	if !strings.Contains(zipEntry(t, full, settingsName), token) {
		t.Error("full export lost the web token")
	}

	// The redacted export holds none of them, in any of its files, and
	// carries exactly the flat layout.
	red, err := s.ExportArchive(true)
	if err != nil {
		t.Fatalf("redacted export: %v", err)
	}
	want := map[string]bool{
		manifestName: true, settingsName: true, channelsName: true,
		rulesName: true, aggregatesName: true, "templates/all.tmpl": true,
	}
	got := map[string]bool{}
	for _, name := range zipNames(t, red) {
		got[name] = true
		body := zipEntry(t, red, name)
		for _, c := range channels {
			for _, v := range c.Config {
				if strings.Contains(body, v) && strings.HasPrefix(v, "MARKER-") {
					t.Errorf("%s in the redacted export still contains marker %q", name, v)
				}
			}
		}
		if strings.Contains(body, token) {
			t.Errorf("%s in the redacted export still contains %q", name, token)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("redacted archive entries = %v, want exactly %v", got, want)
	}
	for name := range want {
		if !got[name] {
			t.Errorf("redacted archive is missing %s", name)
		}
	}
	// The shape survives: the channels, their names and their inert fields.
	if !hasAll(zipEntry(t, red, channelsName), "渠道-exec", "渠道-webhook", "渠道-feishu",
		"fill-ALERT_NTFY_TOPIC", "fill-ALERT_GOTIFY_URL", "fill-ALERT_TELEGRAM_CHAT_ID") {
		t.Error("redacted export lost the set's shape")
	}

	// A fresh directory imports the redacted archive: the preview names
	// what to fill in for every channel it will turn off, the import
	// disables exactly those, and nothing else.
	dst := mustOpen(t, t.TempDir())
	preview, err := dst.ImportPreview(red, noEnv)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !preview.Redacted || preview.Channels != len(channels) {
		t.Fatalf("preview = %+v", preview)
	}
	report, err := dst.Import(red, "", noEnv)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	disabled := map[int]bool{}
	for _, d := range report.Disabled {
		disabled[d.ID] = true
	}
	for _, mc := range preview.MissingCredentials {
		if !mc.Disable {
			t.Errorf("preview says channel %d would stay on: %+v", mc.ID, mc)
		}
		if !disabled[mc.ID] {
			t.Errorf("import did not disable channel %d: %+v", mc.ID, report.Disabled)
		}
	}
	for _, c := range dst.Current().Channels {
		// file, ntfy and email have no required credential in the set
		// (their required fields are inert values), so they stay on.
		on := c.Type == "file" || c.Type == "ntfy" || c.Type == "email"
		if c.IsEnabled() != on {
			t.Errorf("channel %d (%s) enabled = %v, want %v", c.ID, c.Type, c.IsEnabled(), on)
		}
	}
}

// The upload caps hold: an entry that inflates past the per-file cap, more
// entries than an archive may carry, and an archive bigger than the whole
// cap are all refused before anything is parsed or written.
func TestImportArchiveLimits(t *testing.T) {
	// One entry inflating past the per-file cap: the archive itself is
	// tiny, the template inside is not.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("templates/huge.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte("x"), maxArchiveFileBytes+1)); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	if _, _, err := readArchive(buf.Bytes()); err == nil || !strings.Contains(err.Error(), "is larger than") {
		t.Errorf("inflating entry: err = %v", err)
	}

	// More entries than an archive may carry.
	buf.Reset()
	zw = zip.NewWriter(&buf)
	for i := 0; i <= maxArchiveFiles; i++ {
		w, err := zw.Create(fmt.Sprintf("f%04d", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	zw.Close()
	if _, _, err := readArchive(buf.Bytes()); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("too many entries: err = %v", err)
	}

	// An archive bigger than the whole cap: one entry stored uncompressed,
	// so the archive itself is over the line.
	buf.Reset()
	zw = zip.NewWriter(&buf)
	w, err = zw.CreateHeader(&zip.FileHeader{Name: "big", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte{0}, maxArchiveBytes+1)); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	if _, _, err := readArchive(buf.Bytes()); err == nil || !strings.Contains(err.Error(), "the archive is larger than") {
		t.Errorf("oversized archive: err = %v", err)
	}
}
