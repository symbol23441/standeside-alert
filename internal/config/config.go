// Package config owns the configuration directory: the four JSON files, the
// templates/ directory next to them, and the backups/ directory that keeps
// the last five versions of the whole set. It is the one API the web editor
// and the dispatcher both call, so a page save and a round of the sender see
// the same files under the same rules.
//
// The directory is resolved once, in priority order: the Options.Dir flag,
// then the ALERT_CONFIG_DIR environment variable, then config/ next to the
// executable. Starting from any working directory therefore reads the same
// configuration, and moving the whole directory moves the configuration.
// A directory that is missing, or that is missing one of its files, is
// initialized with empty defaults on Open, so a fresh installation starts
// with nothing configured.
//
// The files:
//
//	settings.json    run parameters; every field optional, defaults in code
//	channels.json    channel instances: numeric id, name, type, enabled, params
//	rules.json       ordered dispatch rules (postproc.RuleEntry), channels by id
//	aggregates.json  ordered aggregate rules (the aggregate package's array)
//	templates/       message template files the rules name
//
// Loading compiles and validates the whole set — file formats, channel types
// and parameter keys (against the channel package's declarations), rule
// targets, template references — and every problem is reported naming the
// file and the entry it is on. A set that does not validate never replaces
// the one in use: the previous configuration keeps working until the files
// are fixed, which is what makes a broken template or reference survivable.
//
// Writing goes through Save, or through AddChannel, RemoveChannel and
// Restore, which call it. The caller passes the digest of the set it read;
// under a per-directory lock the store compares that digest with the disk,
// stages and validates the new set in a temporary directory, keeps the
// current set as one backup version (backups/, at most five, oldest pruned,
// a restore backs up first too), and then replaces the files one atomic
// rename at a time, rules.json last because it is the one that references
// everything else. A digest that no longer matches the disk fails with
// ErrConflict instead of overwriting an edit made elsewhere. Channel ids are
// handed out from a counter in channels.json that only ever grows, so an id
// is never reused after its channel is deleted.
//
// Reload re-reads the directory and swaps in a changed set that validates, so
// a running dispatcher picks up hand edits as well as its own saves. The
// process environment is read-only input: Resolved applies ALERT_*
// overrides on top of settings.json for the run, and no value that came from
// the environment is ever written to a file.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// The names of everything the directory holds.
const (
	settingsName   = "settings.json"
	channelsName   = "channels.json"
	rulesName      = "rules.json"
	aggregatesName = "aggregates.json"
	templatesName  = "templates"
	backupsName    = "backups"
	stagingName    = ".staging"
	lockName       = ".lock"

	// configDirEnv is the environment variable that names the directory
	// when the --config-dir flag does not.
	configDirEnv = "ALERT_CONFIG_DIR"
	// defaultDirName is the directory name used when neither the flag nor
	// the environment names one: config/ next to the executable.
	defaultDirName = "config"
)

// Options is how Open is told where the configuration lives.
type Options struct {
	// Dir is the config directory to use. Empty means the ALERT_CONFIG_DIR
	// environment variable, then config/ next to the executable.
	Dir string
}

// Store is one open configuration directory: the current, validated set and
// the writes that go through it. Its methods are safe for concurrent use.
type Store struct {
	mu     sync.Mutex
	dir    string
	snap   *Snapshot
	digest string
}

// Open resolves the config directory, initializes what is missing, and loads
// and validates the set. An invalid set is an error that names the file and
// entry: the caller should report it and not start, and the files are left
// exactly as they are.
func Open(opts Options) (*Store, error) {
	dir, err := resolveDir(opts.Dir, os.Getenv, os.Executable)
	if err != nil {
		return nil, err
	}
	if err := initDir(dir); err != nil {
		return nil, err
	}
	sb, err := loadSet(dir)
	if err != nil {
		return nil, err
	}
	snap, err := compileSet(sb, filepath.Join(dir, templatesName))
	if err != nil {
		return nil, err
	}
	return &Store{dir: dir, snap: snap, digest: digestOf(sb)}, nil
}

// resolveDir applies the directory priority: the flag, ALERT_CONFIG_DIR,
// then config/ next to the executable. exe and getenv are parameters so a
// test can pin them.
func resolveDir(flag string, getenv func(string) string, exe func() (string, error)) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if v := getenv(configDirEnv); v != "" {
		return v, nil
	}
	exePath, err := exe()
	if err != nil {
		return "", fmt.Errorf("no config directory: --config-dir and %s are unset, and the executable's own directory cannot be located: %v", configDirEnv, err)
	}
	return filepath.Join(filepath.Dir(exePath), defaultDirName), nil
}

// initDir creates the directory and any of its files that is not there, so
// first use starts from an empty configuration and a hand-deleted file comes
// back empty rather than taking the set down. Existing files are left alone.
func initDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create config directory %s: %v", dir, err)
	}
	// The configuration carries credentials, so the directory is the
	// owner's alone, whatever it was before.
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("cannot restrict %s: %v", dir, err)
	}
	if err := ensureFile(filepath.Join(dir, settingsName), []byte("{}\n")); err != nil {
		return err
	}
	channels, err := marshalJSON(channelFile{NextID: 1, Channels: []Channel{}})
	if err != nil {
		return err
	}
	if err := ensureFile(filepath.Join(dir, channelsName), channels); err != nil {
		return err
	}
	rules, err := marshalRules(nil)
	if err != nil {
		return err
	}
	if err := ensureFile(filepath.Join(dir, rulesName), rules); err != nil {
		return err
	}
	if err := ensureFile(filepath.Join(dir, aggregatesName), []byte("[]\n")); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, templatesName), 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %v", filepath.Join(dir, templatesName), err)
	}
	return nil
}

// ensureFile writes content to path when path does not exist yet.
func ensureFile(path string, content []byte) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return atomicWrite(path, content)
}

// Dir is the configuration directory the store works on.
func (s *Store) Dir() string { return s.dir }

// Current is the validated set now in use. It is shared: read it, and for an
// edit work on Clone. It changes when Save (or its wrappers) or Reload
// applies a set, so take a reference once per round of use.
func (s *Store) Current() *Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// Digest identifies the byte content of the set Current was loaded from.
// Pass it back to Save; a digest that no longer matches the disk means the
// configuration changed in between, and Save refuses.
func (s *Store) Digest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.digest
}

// Reload re-reads the directory. A set whose bytes are unchanged is a no-op;
// a changed set that validates is swapped in and reported as changed; a
// changed set that does not validate is an error and the previous set stays
// in use. The error repeats on every call while the files stay broken, so a
// caller that logs should log the transition, not every round.
func (s *Store) Reload() (changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sb, err := loadSet(s.dir)
	if err != nil {
		return false, err
	}
	d := digestOf(sb)
	if d == s.digest {
		return false, nil
	}
	snap, err := compileSet(sb, filepath.Join(s.dir, templatesName))
	if err != nil {
		return false, err
	}
	s.snap, s.digest = snap, d
	return true, nil
}
