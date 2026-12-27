package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
)

// A chat's log does not grow forever: once it reaches twice segmentSize, its
// older part moves to archive/<chat>/ as gzip files of about segmentSize each
// (before compression). Only the newest messages stay in chats/<id>.log.
//
// A message's position never changes, whichever file it is in. Offsets count
// from the chat's first byte ever, and a segment's name records the range of
// offsets and ids it holds. So page cursors survive rotation, and any message
// is found by reading one small file.

const segmentSize = 128 << 10

type segment struct{ start, end, first, last int64 }

func (g segment) name() string {
	return fmt.Sprintf("%012d-%d-%d-%d.gz", g.start, g.end, g.first, g.last)
}

func (s *Store) archiveDir(chat string) string { return filepath.Join(s.dir, "archive", chat) }

// readSegment returns a segment uncompressed. The result is only valid until the
// next call, as buffers are reused. Caller holds mu.
func (s *Store) readSegment(c *Chat, g segment) ([]byte, error) {
	f, err := os.Open(filepath.Join(s.archiveDir(c.ID), g.name()))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	z := &s.unzip
	s.unzipIn.Reset(f)
	if err := z.Reset(&s.unzipIn); err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	if n := int(g.end - g.start); cap(s.unzipped) < n {
		s.unzipped = make([]byte, n)
	}
	b := s.unzipped[:g.end-g.start]
	if _, err := io.ReadFull(z, b); err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	if n, err := z.Read(make([]byte, 1)); n != 0 || err != io.EOF { // also verifies the checksum
		return nil, fmt.Errorf("%s is damaged: %v", f.Name(), err)
	}
	return b, nil
}

func writeSegment(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	z, _ := gzip.NewWriterLevel(f, gzip.BestSpeed) // the other levels need far more memory
	_, err = z.Write(b)
	if err == nil {
		err = z.Close()
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// loadSegments lists the archive of a chat whose log starts with message
// firstID (0 if the log is empty).
func (s *Store) loadSegments(c *Chat, firstID int64) error {
	c.segs, c.base = nil, 0
	dir := s.archiveDir(c.ID)
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, f := range files {
		p := filepath.Join(dir, f.Name())
		if strings.HasSuffix(f.Name(), ".tmp") {
			os.Remove(p)
			continue
		}
		var g segment
		if _, err := fmt.Sscanf(f.Name(), "%d-%d-%d-%d.gz", &g.start, &g.end, &g.first, &g.last); err != nil || g.name() != f.Name() {
			continue // not ours
		}
		if firstID > 0 && g.first >= firstID {
			// Rotation was interrupted before the log was cut, so the log still
			// has these messages, and possibly newer deletions.
			if err := os.Remove(p); err != nil {
				return err
			}
			continue
		}
		c.segs = append(c.segs, g)
	}
	slices.SortFunc(c.segs, func(a, b segment) int { return int(a.first - b.first) })
	next := int64(1)
	for _, g := range c.segs {
		if g.start != c.base || g.first != next {
			return fmt.Errorf("archive has a gap before %s", g.name())
		}
		c.base, next = g.end, g.last+1
	}
	if firstID > 0 && firstID != next {
		return fmt.Errorf("log starts at message %d, but the archive ends at %d", firstID, next-1)
	}
	return nil
}

// rotate moves the older part of a long log to the archive. Only the goroutine
// that appends to logs may call it. The slow work happens without the lock; if
// a message is erased meanwhile, the result is discarded and the next call
// starts over, so nothing deleted can survive in the archive.
func (s *Store) rotate(c *Chat) error {
	s.mu.Lock()
	size, erased, next := c.size-c.base, c.erased, int64(1)
	if n := len(c.segs); n > 0 {
		next = c.segs[n-1].last + 1
	}
	s.mu.Unlock()
	if size < 2*s.segSize {
		return nil
	}
	dir, log := s.archiveDir(c.ID), s.logPath(c.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Compressing needs a large, mostly untouched buffer. Taking it fresh from
	// the system, and giving it back, keeps the process small.
	debug.FreeOSMemory()
	defer debug.FreeOSMemory()
	var segs []segment
	defer func() { // whatever was not renamed into place
		for _, g := range segs {
			os.Remove(filepath.Join(dir, g.name()+".tmp"))
		}
		os.Remove(log + ".tmp")
	}()

	f, err := os.Open(log)
	if err != nil {
		return err
	}
	defer f.Close()
	at := int64(0)
	buf := make([]byte, s.segSize)
	for size-at >= 2*s.segSize {
		if _, err := f.ReadAt(buf, at); err != nil {
			return err
		}
		b := buf[:bytes.LastIndexByte(buf, '\n')+1]
		if len(b) == 0 {
			return errors.New("message longer than an archive file")
		}
		g := segment{c.base + at, c.base + at + int64(len(b)), next, next + int64(bytes.Count(b, []byte{'\n'})) - 1}
		segs = append(segs, g)
		if err := writeSegment(filepath.Join(dir, g.name()+".tmp"), b); err != nil {
			return err
		}
		at += int64(len(b))
		next = g.last + 1
	}
	if err := writeSync(log+".tmp", io.NewSectionReader(f, at, size-at)); err != nil {
		return err
	}
	f.Close()

	s.mu.Lock()
	defer s.mu.Unlock()
	if c.erased != erased || s.st.Chats[c.ID] != c {
		return nil
	}
	for _, g := range segs {
		p := filepath.Join(dir, g.name())
		if err := os.Rename(p+".tmp", p); err != nil {
			return err
		}
	}
	// The archive must be safe before the log loses anything.
	syncDir(dir)
	syncDir(filepath.Dir(dir))
	if err := os.Rename(log+".tmp", log); err != nil {
		return err
	}
	syncDir(filepath.Dir(log))
	c.segs = append(c.segs, segs...)
	c.base += at
	return nil
}
