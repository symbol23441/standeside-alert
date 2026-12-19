package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// ErrConflict is what Save fails with when the set on disk no longer matches
// the digest the caller read: something changed in between, and overwriting
// it would lose that change. Reload (or read the files again) and save on
// top of the new state.
var ErrConflict = errors.New("config changed since it was read")

// Save replaces the whole set with next, atomically and on one condition:
// baseDigest, the Digest the caller read next against, still matches the
// disk. An empty baseDigest skips that check, for a caller that holds the
// store's own state; the wrappers pass s.Digest(). summary describes the
// change for the backup that keeps the current set; an empty one is
// recorded as such. The set is staged and validated in full before anything
// on disk moves, so a rejected save changes nothing.
func (s *Store) Save(next *Snapshot, baseDigest, summary string) error {
	sb, err := snapshotBytes(next)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyLocked(sb, summary, baseDigest)
}

// saveLocked is Save for a caller that already holds the store's mutex and
// works on the store's own digest.
func (s *Store) saveLocked(next *Snapshot, summary string) error {
	sb, err := snapshotBytes(next)
	if err != nil {
		return err
	}
	return s.applyLocked(sb, summary, s.digest)
}

// AddChannel saves c as a new instance, with the next id from the counter
// that never reuses one. summary describes the change; one is made up when
// empty.
func (s *Store) AddChannel(c Channel, summary string) (Channel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snap.Clone()
	c.ID = next.NextID
	c.Enabled = enabledOrNil(c.Enabled)
	next.NextID = c.ID + 1
	next.Channels = append(next.Channels, c)
	if summary == "" {
		summary = fmt.Sprintf("add channel #%d %s", c.ID, c.Name)
	}
	if err := s.saveLocked(next, summary); err != nil {
		return Channel{}, err
	}
	return c, nil
}

// RemoveChannel deletes the instance with that id. A rule that still sends
// to it is an error naming the rules — a channel a rule references cannot be
// deleted until the rule lets go of it. summary describes the change.
func (s *Store) RemoveChannel(id int, summary string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snap.Clone()
	at, victim := -1, Channel{}
	for i, c := range next.Channels {
		if c.ID == id {
			at, victim = i, c
			break
		}
	}
	if at < 0 {
		return fmt.Errorf("no channel #%d", id)
	}
	var refs []int
	for i, r := range next.Rules {
		for _, to := range r.To {
			if to == id {
				refs = append(refs, i+1)
				break
			}
		}
	}
	if len(refs) > 0 {
		return fmt.Errorf("channel #%d (%s) is referenced by rule %s; change or delete the rule first", id, victim.Name, ruleNums(refs))
	}
	next.Channels = append(next.Channels[:at], next.Channels[at+1:]...)
	if summary == "" {
		summary = fmt.Sprintf("remove channel #%d %s", id, victim.Name)
	}
	return s.saveLocked(next, summary)
}

// enabledOrNil normalizes an added channel's enabled flag: nil means enabled.
func enabledOrNil(b *bool) *bool {
	if b != nil && *b {
		return nil
	}
	return b
}

// ruleNums is "1, 3" for [1 3].
func ruleNums(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}

// applyLocked is the one write path: under the store's mutex and the
// directory lock, check for conflict, stage and validate the new set, back
// the current one up, then swap the files in. The store's snapshot and
// digest move only when every file is in place.
func (s *Store) applyLocked(sb setBytes, summary, baseDigest string) error {
	unlock, err := lockDir(s.dir)
	if err != nil {
		return err
	}
	defer unlock()

	current, err := readSet(s.dir)
	if err != nil {
		return err
	}
	if baseDigest != "" && baseDigest != digestOf(current) {
		return fmt.Errorf("%w: reload it and try again", ErrConflict)
	}

	staging := filepath.Join(s.dir, stagingName)
	defer os.RemoveAll(staging) // a failed save leaves nothing behind
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	staged, err := writeSetTo(staging, sb)
	if err != nil {
		return err
	}
	snap, err := compileSet(staged, filepath.Join(staging, templatesName))
	if err != nil {
		return err
	}

	if nextDigest := digestOf(sb); nextDigest != digestOf(current) {
		if err := backupCurrent(s.dir, current, summary); err != nil {
			return fmt.Errorf("cannot back up the current configuration: %v", err)
		}
	}
	if err := writeSet(s.dir, sb, current); err != nil {
		return err
	}
	s.snap, s.digest = snap, digestOf(sb)
	// Housekeeping only: if pruning fails, an extra version lingers until
	// the next save prunes it again. The set is committed either way, so
	// this must not read as a failed save.
	_ = pruneBackups(s.dir)
	return nil
}

// lockDir takes an exclusive lock on the directory's .lock file, so two
// processes that both write through this package serialize, and the second
// one's digest check sees the first one's files. A hand editor takes no
// lock; the digest check is what covers it.
func lockDir(dir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %v", filepath.Join(dir, lockName), err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot lock %s: %v", filepath.Join(dir, lockName), err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// writeSetTo writes sb as the set's files under dir (which is created), the
// staging step: bytes first, validation second, real files last.
func writeSetTo(dir string, sb setBytes) (setBytes, error) {
	if err := os.MkdirAll(filepath.Join(dir, templatesName), 0o700); err != nil {
		return setBytes{}, err
	}
	for _, name := range sortedTemplates(sb.templates) {
		if err := atomicWrite(filepath.Join(dir, templatesName, name), []byte(sb.templates[name])); err != nil {
			return setBytes{}, err
		}
	}
	if err := atomicWrite(filepath.Join(dir, settingsName), sb.settings); err != nil {
		return setBytes{}, err
	}
	if err := atomicWrite(filepath.Join(dir, channelsName), sb.channels); err != nil {
		return setBytes{}, err
	}
	if err := atomicWrite(filepath.Join(dir, rulesName), sb.rules); err != nil {
		return setBytes{}, err
	}
	if err := atomicWrite(filepath.Join(dir, aggregatesName), sb.aggregates); err != nil {
		return setBytes{}, err
	}
	return sb, nil
}

// writeSet moves a staged, validated set into the live directory: the
// templates first (the rules may name new ones), then the three files that
// stand alone, then rules.json, the file that references the rest. Every
// file lands by one rename; what a crash in between leaves behind is a set
// that validates to the old or the new side, and Reload keeps the set in use
// until it does.
func writeSet(dir string, sb setBytes, current setBytes) error {
	if err := os.MkdirAll(filepath.Join(dir, templatesName), 0o700); err != nil {
		return err
	}
	for _, name := range sortedTemplates(sb.templates) {
		if err := atomicWrite(filepath.Join(dir, templatesName, name), []byte(sb.templates[name])); err != nil {
			return err
		}
	}
	for _, name := range sortedTemplates(current.templates) {
		if _, ok := sb.templates[name]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(dir, templatesName, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, f := range []struct {
		name string
		data []byte
	}{
		{settingsName, sb.settings}, {channelsName, sb.channels}, {aggregatesName, sb.aggregates},
		{rulesName, sb.rules},
	} {
		if err := atomicWrite(filepath.Join(dir, f.name), f.data); err != nil {
			return fmt.Errorf("%s: %v", f.name, err)
		}
	}
	return nil
}

// atomicWrite replaces path with data: a temporary file in the same
// directory, mode 0600, renamed over the name — readers see one or the
// other, never a half-written file.
func atomicWrite(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".write-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Chmod(0o600); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = werr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// sortedTemplates is a template map's names, in a stable order.
func sortedTemplates(templates map[string]string) []string {
	names := make([]string, 0, len(templates))
	for name := range templates {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
