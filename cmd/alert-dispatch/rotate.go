package main

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"standeside-alert/internal/channel"
)

func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

func housekeeping(st *state) {
	if !cfg.rotate {
		return
	}
	err := func() error {
		if _, err := rotateIfDue(cfg.alertsFile, st, true); err != nil {
			return err
		}
		if err := pruneArchives(cfg.alertsFile, cfg.retainDays, cfg.compress); err != nil {
			return err
		}
		for _, path := range sentLogs() {
			if _, err := rotateIfDue(path, st, false); err != nil {
				return err
			}
			if err := pruneArchives(path, cfg.retainDays, cfg.compress); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		logf("housekeeping error: %v", err)
	}
}

// sentLogs are the files the configured file channels append to, each once: a bare
// "file" and every numbered instance, on the default path or its own.
func sentLogs() []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range chans {
		f, ok := c.(*channel.File)
		if !ok || seen[f.Path()] {
			continue
		}
		seen[f.Path()] = true
		out = append(out, f.Path())
	}
	return out
}

// rotateDue is the stat-and-rename core the one-shot run and the resident both
// use: path rotates to path.<YYYY-MM-DD>[.n] when a new UTC day has begun or
// the file exceeds maxBytes. guard, when set, gets the file info before the
// rename and vetoes the rotation (the source file rotates only when the cursor
// sits at its EOF). Returns the target path and the file's inode after a
// rename; the inode is unchanged by it and is what a caller draining the tail
// of the old file needs.
func rotateDue(path string, maxBytes int64, guard func(fi os.FileInfo) bool) (target string, inode uint64, rotated bool, err error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	if fi.Size() == 0 {
		return "", 0, false, nil
	}
	stamp := utcDay(fi.ModTime())
	if utcDay(time.Now()) == stamp && fi.Size() < maxBytes {
		return "", 0, false, nil
	}
	if guard != nil && !guard(fi) {
		return "", 0, false, nil
	}
	inode = inodeOf(fi)
	target = path + "." + stamp
	for n := 1; exists(target) || exists(target+".gz"); n++ {
		target = fmt.Sprintf("%s.%s.%d", path, stamp, n)
	}
	if err := os.Rename(path, target); err != nil {
		return "", 0, false, err
	}
	logf("rotated %s -> %s", path, target)
	return target, inode, true, nil
}

// rotateIfDue renames path to path.<YYYY-MM-DD>[.n] when a new UTC day has begun
// or the file exceeds ALERT_ROTATE_MAX_BYTES. Writers keep opening path with
// O_APPEND, so their next write recreates it. Reports whether it rotated.
//
// For the alert source (isSource) we only rotate when the cursor is at EOF.
// A writer may still append between our stat and the rename; that tail is
// drained from the renamed file right here, then the cursor is reset so the
// next run starts the new file at 0.
func rotateIfDue(path string, st *state, isSource bool) (bool, error) {
	var guard func(fi os.FileInfo) bool
	if isSource {
		guard = func(fi os.FileInfo) bool { return inodeOf(fi) == st.Inode && fi.Size() == st.Offset }
	}
	target, inode, rotated, err := rotateDue(path, cfg.rotateMaxBytes, guard)
	if err != nil || !rotated {
		return rotated, err
	}
	if isSource {
		for _, l := range readFrom(target, st.Offset, inode) {
			deliver(st, mark(l.text)) // failures land in the retry queues, saved just below
			st.Offset = l.end
		}
		st.Inode, st.Offset = 0, 0
		if err := saveState(*st); err != nil {
			return true, err
		}
		ensureAlertsFile(path)
	}
	return true, nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// pruneArchives deletes archives older than retainDays and gzips archives not
// from today. retainDays and compress come from the caller's settings: the
// one-shot run passes its own, the resident the snapshot's resolved values.
func pruneArchives(path string, retainDays int, compress bool) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path) + "."
	cutoff := time.Now().Add(-time.Duration(retainDays) * 24 * time.Hour)
	today := utcDay(time.Now())
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, base) {
			continue
		}
		p := filepath.Join(dir, name)
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		mtime := fi.ModTime()
		switch {
		case mtime.Before(cutoff):
			if err := os.Remove(p); err != nil {
				return err
			}
			logf("removed expired archive %s", name)
		case compress && !strings.HasSuffix(name, ".gz") && !strings.HasPrefix(name[len(base):], today):
			if err := gzipFile(p, mtime); err != nil {
				return err
			}
		}
	}
	return nil
}

// gzipFile replaces p with p.gz, keeping p's mtime so retention still counts from the original.
func gzipFile(p string, mtime time.Time) error {
	in, err := os.Open(p)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(p + ".gz")
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	_, err = io.Copy(zw, in)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p + ".gz")
		return err
	}
	if err := os.Chtimes(p+".gz", mtime, mtime); err != nil {
		return err
	}
	return os.Remove(p)
}
