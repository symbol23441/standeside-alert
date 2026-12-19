package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"standeside-alert/internal/postproc"
)

// ruleFor is a dispatch rule that names channel ids.
func ruleFor(ids ...int) postproc.RuleEntry {
	return postproc.RuleEntry{When: `kind="save_test"`, Action: "raw", To: ids}
}

func TestSaveReplacesTheWholeSet(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	next := s.Current().Clone()
	next.Channels = []Channel{hookChannel(1, "saved")}
	next.NextID = 2
	next.Rules = []postproc.RuleEntry{ruleFor(1)}
	next.Aggregates = []byte(`[{"type":"window_burst","name":"b1","when":"kind=\"a\""}]`)
	next.Settings.BatchMax = intPtr(11)
	next.Templates = map[string]string{"done.tmpl": "done ${msg}"}
	if err := s.Save(next, s.Digest(), "the first real set"); err != nil {
		t.Fatal(err)
	}
	// Every file shows its part of the set.
	if got := readAsUser(t, dir, settingsName); !strings.Contains(got, `"batch_max": 11`) {
		t.Fatalf("settings.json = %s", got)
	}
	if got := readAsUser(t, dir, channelsName); !strings.Contains(got, `"next_id": 2`) || !strings.Contains(got, "saved") {
		t.Fatalf("channels.json = %s", got)
	}
	if got := readAsUser(t, dir, rulesName); !strings.Contains(got, "save_test") {
		t.Fatalf("rules.json = %s", got)
	}
	if got := readAsUser(t, dir, aggregatesName); !strings.Contains(got, "b1") {
		t.Fatalf("aggregates.json = %s", got)
	}
	if got := readAsUser(t, dir, filepath.Join(templatesName, "done.tmpl")); got != "done ${msg}" {
		t.Fatalf("template = %q", got)
	}
	// No backup for a save that changed nothing: the init set became the
	// first real set (one backup), and re-saving identical content makes no
	// new version.
	backups, err := s.Backups()
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups after the first save = %v err=%v", backups, err)
	}
	if backups[0].Summary != "the first real set" || backups[0].Time.IsZero() {
		t.Fatalf("backup meta = %+v", backups[0])
	}
	if err := s.Save(s.Current().Clone(), s.Digest(), "identical"); err != nil {
		t.Fatal(err)
	}
	if backups, _ := s.Backups(); len(backups) != 1 || backups[0].Summary != "the first real set" {
		t.Fatalf("an identical save made a backup: %v", backups)
	}
	next.Settings.BatchMax = intPtr(12)
	if err := s.Save(next, s.Digest(), "batch_max 12"); err != nil {
		t.Fatal(err)
	}
	backups, err = s.Backups()
	if err != nil || len(backups) != 2 {
		t.Fatalf("backups = %v err=%v", backups, err)
	}
	if backups[0].Summary != "batch_max 12" {
		t.Fatalf("backup meta = %+v", backups[0])
	}
	// The store and the disk agree, so the next reload sees nothing new.
	if changed, err := s.Reload(); changed || err != nil {
		t.Fatalf("reload after save: changed=%v err=%v", changed, err)
	}
}

// The digest the caller read is the write's precondition: a save on top of
// files that moved since is refused, and nothing is touched.
func TestSaveConflict(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if _, err := s.AddChannel(hookChannel(0, "one"), ""); err != nil {
		t.Fatal(err)
	}
	base := s.Digest()
	// Someone else edits the files.
	writeAsUser(t, dir, settingsName, "{\n  \"batch_max\": 99\n}\n")
	next := s.Current().Clone()
	next.Channels[0].Name = "renamed"
	err := s.Save(next, base, "rename")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale save: %v", err)
	}
	if got := readAsUser(t, dir, settingsName); !strings.Contains(got, "99") {
		t.Fatalf("the external edit was overwritten: %s", got)
	}
	if s.Current().Channels[0].Name != "one" {
		t.Fatal("the rejected save changed the store")
	}
	// Saving on top of the new state works.
	if _, err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	next = s.Current().Clone()
	next.Channels[0].Name = "renamed"
	if err := s.Save(next, s.Digest(), "rename"); err != nil {
		t.Fatal(err)
	}
}

// A set that does not validate is never written: the disk, the digest and
// the store all stay where they were, and no backup is taken.
func TestSaveRejectsInvalid(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if _, err := s.AddChannel(hookChannel(0, "one"), ""); err != nil {
		t.Fatal(err)
	}
	before := readAsUser(t, dir, channelsName)
	digest := s.Digest()

	next := s.Current().Clone()
	next.Rules = []postproc.RuleEntry{ruleFor(9)} // no such channel
	err := s.Save(next, s.Digest(), "bad rule")
	if err == nil || !strings.Contains(err.Error(), "rules.json") {
		t.Fatalf("bad rule save: %v", err)
	}
	if readAsUser(t, dir, channelsName) != before || s.Digest() != digest {
		t.Fatal("a rejected save changed something")
	}

	// The same for a template the rules name that the set does not carry.
	next = s.Current().Clone()
	next.Rules = []postproc.RuleEntry{{When: `kind="x"`, Action: "render", Template: "gone.tmpl"}}
	err = s.Save(next, s.Digest(), "missing template")
	if err == nil || !strings.Contains(err.Error(), "gone.tmpl") {
		t.Fatalf("missing template save: %v", err)
	}
	// And a broken template the rules never mention still stops the save.
	next = s.Current().Clone()
	next.Templates = map[string]string{"broken.tmpl": "oops ${unclosed"}
	err = s.Save(next, s.Digest(), "broken template")
	if err == nil || !strings.Contains(err.Error(), "broken.tmpl") {
		t.Fatalf("broken template save: %v", err)
	}
	if s.Current().NextID != 2 || len(s.Current().Channels) != 1 {
		t.Fatal("store state moved")
	}
	// None of the rejected saves took a backup: backups count how many
	// changes succeeded.
	if backups, _ := listBackups(filepath.Join(dir, backupsName)); len(backups) != 1 {
		t.Fatalf("backups after rejected saves: %v", backups)
	}
}

// Templates come and go with the set; files nobody wrote stay alone.
func TestTemplatesFollowTheSet(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	next := s.Current().Clone()
	next.Templates = map[string]string{"a.tmpl": "A", "b.tmpl": "B"}
	if err := s.Save(next, s.Digest(), "two templates"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.tmpl", "b.tmpl"} {
		if _, err := os.Stat(filepath.Join(dir, templatesName, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, templatesName, "my notes.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	next = s.Current().Clone()
	next.Templates = map[string]string{"a.tmpl": "A2"}
	if err := s.Save(next, s.Digest(), "one template"); err != nil {
		t.Fatal(err)
	}
	if got := readAsUser(t, dir, filepath.Join(templatesName, "a.tmpl")); got != "A2" {
		t.Fatalf("a.tmpl = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, templatesName, "b.tmpl")); !os.IsNotExist(err) {
		t.Fatal("b.tmpl survived a set without it")
	}
	if got, err := os.ReadFile(filepath.Join(dir, templatesName, "my notes.txt")); err != nil || string(got) != "mine" {
		t.Fatalf("stray file: %q %v", got, err)
	}
}

// Six changes, five backups: the oldest versions fall off.
func TestBackupPrune(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	summaries := []string{"one", "two", "three", "four", "five", "six"}
	for _, sum := range summaries {
		next := s.Current().Clone()
		n := next.Settings.BatchMax
		if n == nil {
			next.Settings.BatchMax = intPtr(1)
		} else {
			*n++
			next.Settings.BatchMax = n
		}
		if err := s.Save(next, s.Digest(), sum); err != nil {
			t.Fatalf("%s: %v", sum, err)
		}
	}
	backups, err := s.Backups()
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 5 {
		t.Fatalf("%d backups, want 5: %v", len(backups), backups)
	}
	// Newest first, oldest pruned.
	if backups[0].Summary != "six" || backups[4].Summary != "two" {
		t.Fatalf("summaries: %v", backups)
	}
	for i := 1; i < len(backups); i++ {
		if backups[i-1].Name <= backups[i].Name {
			t.Fatalf("not newest first: %v vs %v", backups[i-1].Name, backups[i].Name)
		}
	}
}

func TestRestore(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if _, err := s.AddChannel(hookChannel(0, "v1"), "add v1"); err != nil {
		t.Fatal(err)
	}
	// A second state, then back to the first: the version a save keeps is
	// the set as it was before it, so the second backup holds the v1 state.
	if _, err := s.AddChannel(hookChannel(0, "v2"), "add v2"); err != nil {
		t.Fatal(err)
	}
	if len(s.Current().Channels) != 2 {
		t.Fatalf("current = %+v", s.Current())
	}
	backups, _ := s.Backups()
	if len(backups) != 2 {
		t.Fatalf("backups before restore: %v", backups)
	}
	v1 := backups[0].Name // newest: the set before v2 was added
	if err := s.Restore(v1, s.Digest()); err != nil {
		t.Fatal(err)
	}
	if len(s.Current().Channels) != 1 || s.Current().Channels[0].Name != "v1" {
		t.Fatalf("restored current = %+v", s.Current())
	}
	if got := readAsUser(t, dir, channelsName); !strings.Contains(got, "v1") || strings.Contains(got, "v2") {
		t.Fatalf("channels.json after restore = %s", got)
	}
	// The restore itself was backed up, so it can be undone.
	backups, _ = s.Backups()
	if len(backups) != 3 {
		t.Fatalf("backups after restore: %v", backups)
	}
	if !strings.Contains(backups[0].Summary, "before restoring "+v1) {
		t.Fatalf("restore backup summary = %q", backups[0].Summary)
	}
	// The restored counter keeps handing out fresh ids.
	if c, err := s.AddChannel(hookChannel(0, "after"), ""); err != nil || c.ID != 2 {
		t.Fatalf("add after restore: id=%d err=%v", c.ID, err)
	}
}

func TestRestoreGuards(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if _, err := s.AddChannel(hookChannel(0, "one"), ""); err != nil {
		t.Fatal(err)
	}
	backups, _ := s.Backups()
	v1 := backups[0].Name
	// A stale digest is refused, the same as a save.
	if _, err := s.AddChannel(hookChannel(0, "two"), ""); err != nil {
		t.Fatal(err)
	}
	err := s.Restore(v1, s.Digest()+"x")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale restore: %v", err)
	}
	// Names outside backups/ are not taken.
	for _, bad := range []string{"../channels.json", "no-such-backup", "..", ""} {
		if err := s.Restore(bad, s.Digest()); err == nil {
			t.Fatalf("restored %q", bad)
		}
	}
	// A backup that does not validate is refused, and the store stays put.
	os.WriteFile(filepath.Join(dir, backupsName, v1, rulesName), []byte("bogus"), 0o600)
	if err := s.Restore(v1, s.Digest()); err == nil || !strings.Contains(err.Error(), "rules.json") {
		t.Fatalf("restore broken backup: %v", err)
	}
	if len(s.Current().Channels) != 2 {
		t.Fatal("a refused restore changed the set")
	}
}

// The files the set writes are owner-only, as is the directory — the config
// carries credentials.
func TestPermissions(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	if _, err := s.AddChannel(hookChannel(0, "one"), ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{settingsName, channelsName, rulesName, aggregatesName} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v", name, fi.Mode().Perm())
		}
	}
	for _, d := range []string{"", backupsName} {
		fi, err := os.Stat(filepath.Join(dir, d))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Fatalf("dir %q mode = %v", d, fi.Mode().Perm())
		}
	}
}
