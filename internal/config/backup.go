package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// A backup is one 配置版本: the whole set as it was before a successful
// change, kept in backups/<name>/ so a bad edit can be undone. At most
// maxBackups are kept, the oldest pruned; a restore backs the current set up
// first, so even the restore itself is undoable.

const maxBackups = 5

// backupNameRe is the shape of a backup directory name: a UTC timestamp, a
// counter when two versions land in the same second. Everything else under
// backups/ is not ours to touch.
var backupNameRe = regexp.MustCompile(`^\d{8}T\d{6}(-\d+)?$`)

const backupStamp = "20060102T150405"

// Backup is one kept version: its directory name, when it was taken, and the
// change summary the save that created it carried.
type Backup struct {
	Name    string
	Time    time.Time
	Summary string
}

// backupMeta is the meta.json a backup directory carries.
type backupMeta struct {
	Time    string `json:"time"`
	Summary string `json:"summary"`
}

// Backups lists the kept versions, newest first.
func (s *Store) Backups() ([]Backup, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return listBackups(filepath.Join(s.dir, backupsName))
}

func listBackups(backups string) ([]Backup, error) {
	entries, err := os.ReadDir(backups)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Backup
	for _, e := range entries {
		if !e.IsDir() || !backupNameRe.MatchString(e.Name()) {
			continue
		}
		b := Backup{Name: e.Name()}
		if data, err := os.ReadFile(filepath.Join(backups, e.Name(), "meta.json")); err == nil {
			var m backupMeta
			if json.Unmarshal(data, &m) == nil {
				b.Summary = m.Summary
				if t, err := time.Parse(time.RFC3339, m.Time); err == nil {
					b.Time = t
				}
			}
		}
		if b.Time.IsZero() {
			if t, err := time.Parse(backupStamp, e.Name()); err == nil {
				b.Time = t
			}
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

// Restore puts a kept version back, in full and atomically, the way Save
// works: the version's set is validated first, the current set is kept as
// one backup version before anything moves, and baseDigest must still match
// the disk, the same conflict rule a save has. The restored set's channel
// ids come with it, and new ids continue from the counter it carries.
func (s *Store) Restore(name, baseDigest string) error {
	if !backupNameRe.MatchString(name) {
		return fmt.Errorf("%q is not a backup name", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sb, err := loadSet(filepath.Join(s.dir, backupsName, name))
	if err != nil {
		return fmt.Errorf("backup %s: %v", name, err)
	}
	return s.applyLocked(sb, "before restoring "+name, baseDigest)
}

// backupCurrent copies the set in dir into backups/<now>/, with meta.json
// recording the time and the change summary. It copies what is there, even a
// set that does not validate: the version before a change is kept whatever
// the change makes of it, and a restore re-validates before using it.
func backupCurrent(dir string, current setBytes, summary string) error {
	backups := filepath.Join(dir, backupsName)
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return err
	}
	base := time.Now().UTC().Format(backupStamp)
	name := base
	for n := 2; ; n++ {
		if _, err := os.Stat(filepath.Join(backups, name)); os.IsNotExist(err) {
			break
		} else if err != nil {
			return err
		}
		name = base + "-" + strconv.Itoa(n)
	}
	dst := filepath.Join(backups, name)
	if err := os.MkdirAll(filepath.Join(dst, templatesName), 0o700); err != nil {
		return err
	}
	files := []struct {
		name string
		data []byte
	}{
		{settingsName, current.settings}, {channelsName, current.channels},
		{rulesName, current.rules}, {aggregatesName, current.aggregates},
	}
	for _, f := range files {
		if len(f.data) == 0 {
			continue
		}
		if err := atomicWrite(filepath.Join(dst, f.name), f.data); err != nil {
			return err
		}
	}
	for _, name := range sortedTemplates(current.templates) {
		if err := atomicWrite(filepath.Join(dst, templatesName, name), []byte(current.templates[name])); err != nil {
			return err
		}
	}
	meta, err := marshalJSON(backupMeta{Time: time.Now().UTC().Format(time.RFC3339), Summary: summary})
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dst, "meta.json"), meta)
}

// pruneBackups keeps maxBackups versions, removing the oldest by name —
// names are timestamps, so name order is age order. Only names of our own
// shape are ever removed.
func pruneBackups(dir string) error {
	backups := filepath.Join(dir, backupsName)
	entries, err := os.ReadDir(backups)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && backupNameRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	if len(names) <= maxBackups {
		return nil
	}
	sort.Strings(names)
	for _, name := range names[:len(names)-maxBackups] {
		if err := os.RemoveAll(filepath.Join(backups, name)); err != nil {
			return err
		}
	}
	return nil
}
