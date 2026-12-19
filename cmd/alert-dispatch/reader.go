package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// cursor is where the reader stands in the alerts file: which inode it is and
// how far into it the complete lines have been consumed. Both the one-shot run
// and the resident sender keep one, in their own state files.
type cursor struct {
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
}

// line is one complete alert line plus where the cursor goes once it is sent.
type line struct {
	text  string
	end   int64
	inode uint64
}

func inodeOf(fi os.FileInfo) uint64 {
	if s, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Ino)
	}
	return 0
}

// readPending returns the complete lines after the cursor.
//
// Handles rename rotation (inode changed → finish the old file via rotated
// candidates if found, then start the new one at 0) and copytruncate (same
// inode, cursor no longer on a line boundary → start at 0).
func readPending(path string, cur *cursor) []line {
	fi, err := os.Stat(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logf("cannot stat %s: %v", path, err)
		}
		return nil
	}
	curInode, curSize := inodeOf(fi), fi.Size()
	var pending []line

	switch {
	case cur.Inode != 0 && cur.Inode != curInode:
		// Rename rotation. Try to drain the old inode from common rotated names.
		if old := findRotated(path, cur.Inode); old != "" {
			pending = append(pending, readFrom(old, cur.Offset, cur.Inode)...)
		} else {
			logf("inode changed %d→%d, old file not found; lines after offset %d in the old file are skipped",
				cur.Inode, curInode, cur.Offset)
		}
		cur.Inode, cur.Offset = curInode, 0
	case cur.Inode == curInode && !cursorOnBoundary(path, cur.Offset, curSize):
		logf("cursor %d no longer on a line boundary (size %d); assuming copytruncate; rereading from 0",
			cur.Offset, curSize)
		cur.Offset = 0
	case cur.Inode == 0:
		cur.Inode = curInode
	}

	return append(pending, readFrom(path, cur.Offset, curInode)...)
}

// cursorOnBoundary reports whether offset is 0 or immediately follows a newline (file not truncated).
func cursorOnBoundary(path string, offset, size int64) bool {
	if offset == 0 {
		return true
	}
	if size < offset {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, 1)
	_, err = f.ReadAt(b, offset-1)
	return err == nil && b[0] == '\n'
}

func findRotated(path string, inode uint64) string {
	dir, base := filepath.Dir(path), filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, base) || name == base {
			continue
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && inodeOf(fi) == inode {
			return p
		}
	}
	return ""
}

// readFrom returns the complete lines of path starting at offset. A trailing
// line without '\n' is a write in progress and is left for the next run.
// For .gz archives the offset counts uncompressed bytes.
func readFrom(path string, offset int64, inode uint64) []line {
	f, err := os.Open(path)
	if err != nil {
		logf("cannot open %s: %v", path, err)
		return nil
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			logf("cannot read %s: %v", path, err)
			return nil
		}
		defer gz.Close()
		if _, err := io.CopyN(io.Discard, gz, offset); err != nil {
			return nil
		}
		r = gz
	} else if _, err := f.Seek(offset, io.SeekStart); err != nil {
		logf("cannot seek %s: %v", path, err)
		return nil
	}

	var out []line
	br := bufio.NewReaderSize(r, 64*1024)
	pos := offset
	for {
		raw, err := br.ReadBytes('\n')
		if err != nil {
			if err != io.EOF {
				logf("read error in %s: %v", path, err)
			}
			break // EOF with a partial line, or a read error: stop at the last complete line
		}
		pos += int64(len(raw))
		out = append(out, line{string(bytes.ToValidUTF8(raw[:len(raw)-1], []byte("�"))), pos, inode})
	}
	return out
}
