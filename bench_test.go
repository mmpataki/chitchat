package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// Benchmarks run against a chat with a few years of history. They use a
// directory beside the source, because /tmp is often RAM and hides sync costs.

const benchMsgs, benchReacts = 100_000, 20_000

type nullConn struct{ net.Conn }

func (nullConn) Close() error { return nil }

func benchServer(b testing.TB, msgs, reacts int) (*Server, *Chat, []*User) {
	return serverWith(b, msgs, reacts, segmentSize)
}

func serverWith(b testing.TB, msgs, reacts int, segSize int64) (*Server, *Chat, []*User) {
	dir, err := os.MkdirTemp(".", "bench-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { os.RemoveAll(dir) })
	st, err := openStore(dir, segSize)
	if err != nil {
		b.Fatal(err)
	}
	s := newServer(st)
	s.maxUpload = 1 << 20
	c := &Chat{ID: newID(), Name: "Bench", Read: map[string]int64{}, Got: map[string]int64{}}
	var us []*User
	for i := range 10 {
		u := &User{ID: newID(), Name: fmt.Sprint("User ", i), Salt: make([]byte, 16), Hash: make([]byte, 32)}
		st.st.Users[u.ID] = u
		c.Members = append(c.Members, u.ID)
		us = append(us, u)
		cl := newClient(nullConn{}, u.ID, "")
		s.clients[cl] = true
		go func() {
			for range cl.wake {
				cl.take()
			}
		}()
	}
	st.st.Chats[c.ID] = c
	if err := st.save(); err != nil {
		b.Fatal(err)
	}
	seed(b, s, c, us, msgs, reacts)
	return s, c, us
}

func seed(b testing.TB, s *Server, c *Chat, us []*User, msgs, reacts int) {
	var sb strings.Builder
	for i := 1; i <= msgs; i++ {
		fmt.Fprintf(&sb, `{"id":%d,"from":"%s","ts":%d,"text":"message number %d %s","cid":"%024x"}`+"\n",
			i, us[i%10].ID, 1700000000000+int64(i)*1000, i, strings.Repeat("lorem ", i%20), i)
	}
	if err := os.WriteFile(s.logPath(c.ID), []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}
	for i := range reacts {
		if err := s.setReaction(c, int64(1+i*(max(msgs, 1)/max(reacts, 1))), us[i%10].ID, "👍"); err != nil {
			b.Fatal(err)
		}
	}
	err := s.recover(c)
	if err == nil {
		err = s.rotate(c)
	}
	if err != nil {
		b.Fatal(err)
	}
}

func BenchmarkSend(b *testing.B) {
	s, c, us := benchServer(b, 1000, 0)
	for i := 0; b.Loop(); i++ {
		s.post(c.ID, us[0].ID, &Msg{From: us[0].ID, Text: "hello there, how are you", Cid: fmt.Sprint(i)})
	}
}

func BenchmarkSendParallel(b *testing.B) {
	s, c, us := benchServer(b, 1000, 0)
	b.SetParallelism(10)
	b.RunParallel(func(p *testing.PB) {
		for p.Next() {
			s.post(c.ID, us[0].ID, &Msg{From: us[0].ID, Text: "hello there, how are you", Cid: newID()})
		}
	})
}

func benchHistory(b *testing.B, q string) {
	s, c, us := benchServer(b, benchMsgs, benchReacts)
	b.ReportAllocs()
	for b.Loop() {
		w := httptest.NewRecorder()
		r, _ := http.NewRequest("GET", "/api/history?chat="+c.ID+q, nil)
		s.history(w, r, us[0], "")
		if w.Code != 200 {
			b.Fatal(w.Body.String())
		}
	}
}

func BenchmarkHistoryLatest(b *testing.B) { benchHistory(b, "") }

func BenchmarkHistoryArchived(b *testing.B) { benchHistory(b, "&before=9000000") }

func BenchmarkRotate(b *testing.B) {
	s, c, us := benchServer(b, 0, 0)
	var sb strings.Builder
	for i := 1; int64(sb.Len()) < 2*segmentSize; i++ {
		fmt.Fprintf(&sb, `{"id":%d,"from":"%s","ts":%d,"text":"message %d %s","cid":"%s"}`+"\n",
			i, us[i%10].ID, 1700000000000+i*1000, i, strings.Repeat("lorem ", i%20), newID())
	}
	b.ReportAllocs()
	for b.Loop() {
		c.segs, c.base, c.size = nil, 0, int64(sb.Len())
		os.WriteFile(s.logPath(c.ID), []byte(sb.String()), 0o600)
		if err := s.rotate(c); err != nil || len(c.segs) != 1 {
			b.Fatal(err, len(c.segs))
		}
	}
}

func BenchmarkReact(b *testing.B) {
	s, c, us := benchServer(b, benchMsgs, benchReacts)
	for i := 0; b.Loop(); i++ {
		if err := s.react(us[0].ID, &inbound{Chat: c.ID, Seq: int64(i%benchMsgs + 1), Text: "👍"}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFind(b *testing.B) {
	s, c, _ := benchServer(b, benchMsgs, 0)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		if _, _, err := s.find(c, int64(i*7919%benchMsgs+1)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSave(b *testing.B) {
	s, _, _ := benchServer(b, 10, 0)
	for b.Loop() {
		if err := s.save(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpen(b *testing.B) {
	s, c, _ := benchServer(b, benchMsgs, benchReacts)
	for b.Loop() {
		s.recent = nil
		if err := s.recover(c); err != nil {
			b.Fatal(err)
		}
	}
}

// How long opening a chat takes while others are sending non-stop.
func BenchmarkHistoryWhileSending(b *testing.B) {
	s, c, us := benchServer(b, 2000, 100)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := newClient(nullConn{}, us[i].ID, "")
			for {
				select {
				case <-stop:
					return
				default:
					s.inbound(cl, &inbound{T: "send", Chat: c.ID, Text: "hello", Cid: newID()})
				}
			}
		}()
	}
	b.Cleanup(func() { close(stop); wg.Wait() })
	for b.Loop() {
		r, _ := http.NewRequest("GET", "/api/history?chat="+c.ID, nil)
		s.history(httptest.NewRecorder(), r, us[0], "")
	}
}

// The worst case: a word that occurs nowhere, so every message is read.
func BenchmarkSearchAll(b *testing.B) {
	s, _, us := benchServer(b, benchMsgs, 0)
	b.ReportAllocs()
	for b.Loop() {
		r, _ := http.NewRequest("GET", "/api/search?q=nowhere", nil)
		s.search(httptest.NewRecorder(), r, us[0], "")
	}
}
