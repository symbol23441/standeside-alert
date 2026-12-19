package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// mustOpen opens a store over a fresh directory, the way a test wants it.
func mustOpen(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	return s
}

// writeAsUser replaces a config file the way a hand editor does.
func writeAsUser(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readAsUser(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestResolveDirPriority(t *testing.T) {
	env := func(string) string { return "" }
	exe := func() (string, error) { return "/opt/alert/alert", nil }

	if got, err := resolveDir("/chosen", env, exe); err != nil || got != "/chosen" {
		t.Fatalf("flag lost: %q %v", got, err)
	}
	withEnv := func(string) string { return "/from-env" }
	if got, err := resolveDir("", withEnv, exe); err != nil || got != "/from-env" {
		t.Fatalf("env lost: %q %v", got, err)
	}
	if got, err := resolveDir("", env, exe); err != nil || got != "/opt/alert/config" {
		t.Fatalf("fallback: %q %v", got, err)
	}
	exeErr := func() (string, error) { return "", os.ErrInvalid }
	_, err := resolveDir("", env, exeErr)
	if err == nil || !strings.Contains(err.Error(), "no config directory") {
		t.Fatalf("no fallback at all: %v", err)
	}
}

// Starting from any working directory reads the same configuration: the flag
// beats ALERT_CONFIG_DIR, which beats the executable's config/.
func TestOpenPriority(t *testing.T) {
	byFlag, byEnv := t.TempDir(), t.TempDir()
	t.Setenv(configDirEnv, byEnv)
	s := mustOpen(t, byFlag)
	if s.Dir() != byFlag {
		t.Fatalf("flag lost to env: %s", s.Dir())
	}
	s, err := Open(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Dir() != byEnv {
		t.Fatalf("env lost to fallback: %s", s.Dir())
	}
}

func TestOpenInitializes(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	for _, name := range []string{settingsName, channelsName, rulesName, aggregatesName, templatesName} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s not initialized: %v", name, err)
		}
	}
	if got := readAsUser(t, dir, channelsName); !strings.Contains(got, `"next_id": 1`) {
		t.Fatalf("channels.json = %s", got)
	}
	if got := s.Current(); got.NextID != 1 || len(got.Channels) != 0 {
		t.Fatalf("current = %+v", got)
	}
	// Reopening is idempotent: same files, same digest.
	d := s.Digest()
	s2 := mustOpen(t, dir)
	if s2.Digest() != d {
		t.Fatal("reopen changed the digest")
	}
	// A hand-deleted file comes back empty rather than taking the set down.
	os.Remove(filepath.Join(dir, rulesName))
	mustOpen(t, dir)
	if got := readAsUser(t, dir, rulesName); got != "[]\n" {
		t.Fatalf("rules.json = %q after deletion", got)
	}
}

func TestOpenReadsAndValidates(t *testing.T) {
	dir := t.TempDir()
	writeAsUser(t, dir, channelsName, `{"next_id": 2, "channels": [
		{"id": 1, "name": "告警群", "type": "webhook", "config": {"ALERT_WEBHOOK_URL": "http://example.invalid/hook"}}]}`)
	s := mustOpen(t, dir)
	if len(s.Current().Channels) != 1 || s.Current().Channels[0].Name != "告警群" {
		t.Fatalf("current = %+v", s.Current())
	}

	// A set that does not validate stops the start and leaves the files be.
	writeAsUser(t, dir, channelsName, `{"next_id": 3, "channels": [
		{"id": 1, "name": "a", "type": "webhook"}, {"id": 1, "name": "b", "type": "webhook"}]}`)
	_, err := Open(Options{Dir: dir})
	if err == nil || !strings.Contains(err.Error(), "channels.json") || !strings.Contains(err.Error(), "is used twice") {
		t.Fatalf("duplicate id error: %v", err)
	}
}

// A changed set that validates is swapped in; one that does not keeps the
// previous set working and reports where the problem is.
func TestReload(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)

	writeAsUser(t, dir, channelsName, `{"next_id": 2, "channels": [
		{"id": 1, "name": "one", "type": "webhook", "config": {"ALERT_WEBHOOK_URL": "http://example.invalid/1"}}]}`)
	changed, err := s.Reload()
	if err != nil || !changed {
		t.Fatalf("reload: changed=%v err=%v", changed, err)
	}
	if len(s.Current().Channels) != 1 {
		t.Fatalf("current = %+v", s.Current())
	}
	if changed, err := s.Reload(); changed || err != nil {
		t.Fatalf("reload twice: changed=%v err=%v", changed, err)
	}

	writeAsUser(t, dir, rulesName, "not json at all")
	changed, err = s.Reload()
	if err == nil || changed {
		t.Fatalf("broken set: changed=%v err=%v", changed, err)
	}
	if !strings.Contains(err.Error(), "rules.json") {
		t.Fatalf("error does not name the file: %v", err)
	}
	if len(s.Current().Channels) != 1 {
		t.Fatal("the broken set replaced the working one")
	}
	if s.Digest() == "" {
		t.Fatal("digest lost")
	}

	// The old configuration keeps working until the files are fixed, and a
	// fixed set is picked up on the next round.
	writeAsUser(t, dir, rulesName, "[{\"when\": \"kind=\\\"a\\\"\", \"action\": \"raw\"}]\n")
	if changed, err := s.Reload(); !changed || err != nil {
		t.Fatalf("fixed set: changed=%v err=%v", changed, err)
	}
	if len(s.Current().Rules) != 1 {
		t.Fatalf("rules = %+v", s.Current().Rules)
	}
}

func TestReloadMissingFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	d := s.Digest()
	os.Remove(filepath.Join(dir, aggregatesName))
	changed, err := s.Reload()
	if err == nil || changed || !strings.Contains(err.Error(), "aggregates.json") {
		t.Fatalf("missing file: changed=%v err=%v", changed, err)
	}
	if s.Digest() != d || len(s.Current().Channels) != 0 {
		t.Fatal("state moved on a failed reload")
	}
}

// Anything the set holds as bytes — whitespace included — shows up in the
// digest, which is what the conflict check compares.
func TestDigestSeesBytes(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	d := s.Digest()
	writeAsUser(t, dir, settingsName, "{}\n\n")
	changed, err := s.Reload()
	if err != nil || !changed {
		t.Fatalf("whitespace change: changed=%v err=%v", changed, err)
	}
	if s.Digest() == d {
		t.Fatal("digest missed a byte change")
	}
}

// A save and a reload from several goroutines at once: one wins, the rest
// are told to reload, and the store ends up describing the disk exactly.
// Run with -race.
func TestConcurrentSaveAndReload(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	added := 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for k := 0; k < 8; k++ {
				base := s.Digest()
				next := s.Current().Clone()
				next.Channels = append(next.Channels, Channel{
					ID: next.NextID, Name: "w", Type: "webhook",
					Config: map[string]string{"ALERT_WEBHOOK_URL": "http://example.invalid/x"},
				})
				next.NextID++
				err := s.Save(next, base, "add")
				mu.Lock()
				switch {
				case err == nil:
					added++
				case errors.Is(err, ErrConflict):
				default:
					t.Errorf("save: %v", err)
				}
				mu.Unlock()
				if _, err := s.Reload(); err != nil {
					t.Errorf("reload: %v", err)
				}
				_ = s.Current().NextID
			}
		}(i)
	}
	wg.Wait()
	if added == 0 {
		t.Fatal("no save ever won")
	}
	// The store and the disk agree, and every id on disk is distinct.
	sb, err := loadSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	if digestOf(sb) != s.Digest() {
		t.Fatal("store digest does not match the disk")
	}
	snap, err := compileSet(sb, filepath.Join(dir, templatesName))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for _, c := range snap.Channels {
		if seen[c.ID] {
			t.Fatalf("id %d used twice", c.ID)
		}
		seen[c.ID] = true
	}
	if snap.NextID <= len(snap.Channels) {
		t.Fatalf("next_id %d not above %d channels", snap.NextID, len(snap.Channels))
	}
}
