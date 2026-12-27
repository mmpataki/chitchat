package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// One goroutine appends all messages. It takes whatever has queued up, writes
// it with one sync per chat, and only then publishes it. Nobody sees a message
// that could still be lost, and nothing else waits for the disk.

type pending struct {
	c    *Chat
	m    *Msg
	done func(error) // called with mu held; nil if nobody cares
	dup  bool        // already stored; reported through done as errDup
}

type queue struct {
	mu   sync.Mutex
	ops  []*pending
	wake chan struct{}
}

type dupError struct{}

func (dupError) Error() string { return "duplicate message" }

var errDup error = dupError{}

// enqueue never blocks, so it is safe to call with the store locked.
func (s *Server) enqueue(p *pending) {
	s.q.mu.Lock()
	s.q.ops = append(s.q.ops, p)
	s.q.mu.Unlock()
	select {
	case s.q.wake <- struct{}{}:
	default:
	}
}

func (s *Server) commitLoop() {
	for range s.q.wake {
		s.q.mu.Lock()
		ops := s.q.ops
		s.q.ops = nil
		s.q.mu.Unlock()
		for _, c := range s.commit(ops) {
			if err := s.rotate(c); err != nil {
				log.Print("archiving: ", err)
			}
		}
	}
}

type batch struct {
	c    *Chat
	ops  []*pending
	buf  []byte
	size int64
	seq  int64
	err  error
}

// commit stores and publishes messages, and returns the chats that grew.
func (s *Server) commit(ops []*pending) (grown []*Chat) {
	// Only this goroutine moves a chat's size, base and seq, so they stay valid
	// while the lock is released for the disk work.
	var batches []*batch
	s.mu.Lock()
	for _, p := range ops {
		i := slices.IndexFunc(batches, func(b *batch) bool { return b.c == p.c })
		if i < 0 {
			i = len(batches)
			batches = append(batches, &batch{c: p.c, size: p.c.size, seq: p.c.seq})
			if s.st.Chats[p.c.ID] != p.c {
				batches[i].err = errNoChat
			}
		}
		b := batches[i]
		b.ops = append(b.ops, p)
		if b.err != nil {
			continue
		}
		if p.m.Cid != "" {
			key := p.m.From + p.m.Cid
			if p.dup = slices.Contains(s.recent, key); p.dup {
				continue
			}
			if len(s.recent) >= 1000 {
				s.recent = slices.Delete(s.recent, 0, 500)
			}
			s.recent = append(s.recent, key)
		}
		p.m.ID, p.m.TS = b.seq+1, time.Now().UnixMilli()
		line, err := json.Marshal(p.m)
		if err != nil {
			b.err = err
			continue
		}
		b.seq++
		b.buf = append(append(b.buf, line...), '\n')
	}
	s.mu.Unlock()

	for _, b := range batches {
		if b.err == nil && len(b.buf) > 0 {
			b.err = s.write(b)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range batches {
		c := b.c
		if s.st.Chats[c.ID] != c { // deleted meanwhile
			b.err = errNoChat
			s.dropChat(c.ID)
		}
		if b.err == nil {
			c.size += int64(len(b.buf))
			c.seq = b.seq
			s.dirty = s.dirty || len(b.buf) > 0
			grown = append(grown, c)
		}
		for _, p := range b.ops {
			err := b.err
			switch {
			case err != nil:
				if key := p.m.From + p.m.Cid; p.m.Cid != "" && !p.dup { // let a retry through
					s.recent = slices.DeleteFunc(s.recent, func(k string) bool { return k == key })
				}
			case p.dup:
				err = errDup
			default:
				c.last = p.m
				if !p.m.Sys && c.has(p.m.From) {
					c.Read[p.m.From], c.Got[p.m.From] = p.m.ID, p.m.ID
				}
				s.toChat(c, map[string]any{"t": "msg", "chat": c.ID, "m": p.m})
			}
			if p.done != nil {
				p.done(err)
			} else if err != nil && err != error(errNoChat) {
				log.Print(err)
			}
		}
	}
	return grown
}

func (s *Store) write(b *batch) error {
	p := s.logPath(b.c.ID)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.WriteAt(b.buf, b.size-b.c.base); err == nil {
		err = f.Sync()
	}
	if err != nil {
		f.Truncate(b.size - b.c.base)
		return err
	}
	if b.size == 0 {
		syncDir(filepath.Dir(p))
	}
	return nil
}
