package main

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type page struct {
	Msgs   []Msg
	Before int64
	Reacts map[int64]map[string]string
}

func getPage(t *testing.T, s *Server, c *Chat, u *User, before int64) page {
	t.Helper()
	w := httptest.NewRecorder()
	r, _ := http.NewRequest("GET", fmt.Sprintf("/api/history?chat=%s&before=%d", c.ID, before), nil)
	s.history(w, r, u, "")
	var p page
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || w.Code != 200 {
		t.Fatal(w.Code, w.Body.String(), err)
	}
	return p
}

// everything pages back through a chat and checks that ids are 1..n.
func everything(t *testing.T, s *Server, c *Chat, u *User) (msgs []Msg, reacts map[int64]map[string]string) {
	t.Helper()
	reacts = map[int64]map[string]string{}
	for before := int64(0); ; {
		p := getPage(t, s, c, u, before)
		msgs = append(p.Msgs, msgs...)
		for id, r := range p.Reacts {
			reacts[id] = r
		}
		if before = p.Before; before == 0 {
			break
		}
	}
	for i, m := range msgs {
		if m.ID != int64(i+1) {
			t.Fatalf("message %d has id %d", i+1, m.ID)
		}
	}
	return
}

func TestConcurrentSends(t *testing.T) {
	s, c, us := benchServer(t, 0, 0)
	seen := newClient(nullConn{}, us[9].ID, "")
	s.mu.Lock()
	s.clients[seen] = true
	s.mu.Unlock()
	var wg sync.WaitGroup
	for i := range 9 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 60 {
				cid := fmt.Sprint(i, "-", n)
				ok, err := s.post(c.ID, us[i].ID, &Msg{From: us[i].ID, Text: cid, Cid: cid})
				if !ok || err != nil {
					t.Error(ok, err)
				}
				if n%10 == 0 { // resend, and unrelated writes in between
					if ok, err := s.post(c.ID, us[i].ID, &Msg{From: us[i].ID, Text: cid, Cid: cid}); ok || err != nil {
						t.Error("resend stored twice", err)
					}
					s.inbound(newClient(nullConn{}, us[i].ID, ""), &inbound{T: "react", Chat: c.ID, Seq: 1, Text: "👍"})
					s.flush()
				}
			}
		}()
	}
	wg.Wait()
	msgs, reacts := everything(t, s, c, us[0])
	if len(msgs) != 540 || len(reacts[1]) != 9 {
		t.Fatal(len(msgs), reacts)
	}
	next := map[string]int{}
	for _, m := range msgs { // each sender's own order is kept
		if want := fmt.Sprint(strings.Split(m.Text, "-")[0], "-", next[m.From]); m.Text != want {
			t.Fatal(m.Text, "want", want)
		}
		next[m.From]++
	}
	var last int64
	for _, f := range seen.take() { // and everyone hears about messages in id order
		var ev struct {
			T string
			M Msg
		}
		json.Unmarshal(f[bytes.Index(f, []byte(`{"`)):], &ev)
		if ev.T == "msg" {
			if ev.M.ID != last+1 {
				t.Fatal("broadcast", ev.M.ID, "after", last)
			}
			last = ev.M.ID
		}
	}
	if last != 540 {
		t.Fatal(last)
	}
}

func reopen(t *testing.T, s *Server) *Server {
	t.Helper()
	s.lock.Close()
	st, err := openStore(s.dir, s.segSize)
	if err != nil {
		t.Fatal(err)
	}
	return newServer(st)
}

func TestRestartRemembersResends(t *testing.T) {
	s, c, us := benchServer(t, 0, 0)
	m := func() *Msg { return &Msg{From: us[0].ID, Text: "hi", Cid: "abc"} }
	if ok, err := s.post(c.ID, us[0].ID, m()); !ok || err != nil {
		t.Fatal(err)
	}
	s = reopen(t, s)
	if ok, err := s.post(c.ID, us[0].ID, m()); ok || err != nil {
		t.Fatal("stored twice", err)
	}
}

func TestTornAndFailedWrites(t *testing.T) {
	s, c, us := benchServer(t, 100, 0)
	f, _ := os.OpenFile(s.logPath(c.ID), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"id":101,"from":"x`)
	f.Close()
	s = reopen(t, s)
	c = s.st.Chats[c.ID]
	os.Chmod(s.logPath(c.ID), 0o400)
	if os.Getuid() != 0 {
		if ok, err := s.post(c.ID, us[0].ID, &Msg{From: us[0].ID, Text: "a", Cid: "a"}); ok || err == nil {
			t.Fatal("write to a read-only log succeeded")
		}
	}
	os.Chmod(s.logPath(c.ID), 0o600)
	if ok, err := s.post(c.ID, us[0].ID, &Msg{From: us[0].ID, Text: "a", Cid: "a"}); !ok || err != nil {
		t.Fatal("retry after failure refused", err)
	}
	if msgs, _ := everything(t, s, c, us[0]); len(msgs) != 101 {
		t.Fatal(len(msgs))
	}
}

func TestOldReactionsAreConverted(t *testing.T) {
	s, c, us := benchServer(t, 5000, 0)
	a, b := us[0].ID, us[1].ID
	old := filepath.Join(s.dir, "chats", c.ID+".react")
	os.WriteFile(old, []byte("\n1 "+a+" 👍\n\n1023 "+a+" 👍\n\n1024 "+a+" 👍\n\n1024 "+b+" 🎉\n\n1024 "+a+" \n\n5000 "+a+" 👍\n\n5000 "+a+" ❤️\n\n50"), 0o600)
	// A conversion that was interrupted before must not matter.
	os.MkdirAll(s.reactDir(c.ID)+".tmp", 0o700)
	os.WriteFile(s.reactDir(c.ID)+".tmp/0", []byte("junk"), 0o600)
	s = reopen(t, s)
	c = s.st.Chats[c.ID]
	_, got := everything(t, s, c, us[0])
	want := map[int64]map[string]string{1: {a: "👍"}, 1023: {a: "👍"}, 1024: {b: "🎉"}, 5000: {a: "❤️"}}
	for id, r := range got {
		if len(r) == 0 {
			delete(got, id)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatal(got)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old file still there")
	}
}

func TestFindAndErase(t *testing.T) {
	s, c, us := benchServer(t, 3000, 0)
	for _, id := range []int64{1, 2, 1500, 2999, 3000} {
		m, at, err := s.find(c, id)
		if err != nil || m.ID != id {
			t.Fatal(id, m, err)
		}
		if err := s.erase(c, m, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{0, -1, 3001} {
		if _, _, err := s.find(c, id); err == nil {
			t.Fatal("found", id)
		}
	}
	msgs, _ := everything(t, s, c, us[0])
	if len(msgs) != 3000 || !msgs[1499].Del || msgs[1499].Text != "" || msgs[1500].Del {
		t.Fatal("wrong message erased")
	}
}

func TestGroupDeletedWhileSending(t *testing.T) {
	s, c, us := benchServer(t, 10, 5)
	for range 50 {
		go s.post(c.ID, us[0].ID, &Msg{From: us[0].ID, Text: "x"})
	}
	s.mu.Lock()
	s.dropChat(c.ID)
	s.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	for _, p := range []string{s.logPath(c.ID), s.reactDir(c.ID)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal(p, "left behind")
		}
	}
}

func TestOldSnapshotNeverWins(t *testing.T) {
	s, _, _ := benchServer(t, 0, 0)
	s.mu.Lock()
	defer s.mu.Unlock()
	oldB, oldV, _ := s.encodeState()
	s.st.Users["new"] = &User{ID: "new", Name: "New"}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if err := s.writeState(oldB, oldV); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(s.dir, "state.json")); !strings.Contains(string(b), `"new"`) {
		t.Fatal("an older snapshot overwrote a newer one")
	}
}

// segments waits for archiving to finish and returns the result.
func segments(s *Server, c *Chat) []segment {
	time.Sleep(100 * time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	return c.segs
}

func TestRotationWhileInUse(t *testing.T) {
	s, c, us := serverWith(t, 500, 0, 64<<10)
	cursor := getPage(t, s, c, us[0], 0).Before
	want := getPage(t, s, c, us[0], cursor).Msgs
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 150 {
				if ok, err := s.post(c.ID, us[i].ID, &Msg{From: us[i].ID, Text: strings.Repeat("words ", 100), Cid: newID()}); !ok || err != nil {
					t.Error(ok, err)
				}
			}
		}()
	}
	for id := int64(1); id < 500; id += 5 { // delete old messages while they are being archived
		s.mu.Lock()
		err := s.deleteMsg(us[id%10].ID, &inbound{Chat: c.ID, Seq: id})
		s.mu.Unlock()
		if err != nil {
			t.Error(id, err)
		}
		getPage(t, s, c, us[0], 0)
	}
	wg.Wait()
	check := func() {
		t.Helper()
		if n := len(segments(s, c)); n < 5 || c.size-c.base > 3*s.segSize {
			t.Fatal(n, "segments, log is", c.size-c.base)
		}
		msgs, _ := everything(t, s, c, us[0])
		if len(msgs) != 1700 {
			t.Fatal(len(msgs))
		}
		for _, m := range msgs {
			if gone := m.ID < 500 && m.ID%5 == 1; m.Del != gone || (m.Text == "") != gone {
				t.Fatal("message", m.ID, m)
			}
		}
	}
	check()
	got := getPage(t, s, c, us[0], cursor).Msgs // a cursor handed out before rotation
	if len(got) != len(want) || got[0].ID != want[0].ID {
		t.Fatal("cursor moved from", want[0].ID, "to", got[0].ID)
	}
	s = reopen(t, s)
	c = s.st.Chats[c.ID]
	check()
}

func TestEraseInArchive(t *testing.T) {
	s, c, us := serverWith(t, 2000, 0, 16<<10)
	author := us[2].ID // wrote messages 2, 12, 22...
	contains := func(text string) bool {
		for _, g := range segments(s, c) {
			if b, err := s.readSegment(c, g); err != nil {
				t.Fatal(err)
			} else if strings.Contains(string(b), text) {
				return true
			}
		}
		return false
	}
	if !contains("message number 12 ") {
		t.Fatal("message 12 is not archived")
	}
	s.mu.Lock()
	err := s.deleteMsg(author, &inbound{Chat: c.ID, Seq: 12})
	if err == nil {
		err = s.react(us[0].ID, &inbound{Chat: c.ID, Seq: 13, Text: "👍"})
	}
	s.mu.Unlock()
	if err != nil || contains("message number 12 ") {
		t.Fatal("still there", err)
	}
	msgs, reacts := everything(t, s, c, us[0])
	if !msgs[11].Del || msgs[10].Del || msgs[12].Del || len(reacts[13]) != 1 {
		t.Fatal(msgs[10:13], reacts)
	}
}

func TestInterruptedRotation(t *testing.T) {
	s, c, us := serverWith(t, 100, 0, 16<<10)
	var whole []byte
	n := 100
	for len(segments(s, c)) == 0 {
		whole, _ = os.ReadFile(s.logPath(c.ID))
		n = strings.Count(string(whole), "\n")
		s.post(c.ID, us[0].ID, &Msg{From: us[0].ID, Text: strings.Repeat("a", 3000)})
	}
	// As if power failed after the archive was written but before the log was cut.
	os.WriteFile(s.logPath(c.ID), whole, 0o600)
	os.WriteFile(filepath.Join(s.archiveDir(c.ID), "x.gz.tmp"), []byte("junk"), 0o600)
	s = reopen(t, s)
	c = s.st.Chats[c.ID]
	if msgs, _ := everything(t, s, c, us[0]); len(msgs) != n {
		t.Fatal(len(msgs), "want", n)
	}
}

func TestMissingArchiveIsReported(t *testing.T) {
	s, c, _ := serverWith(t, 1000, 0, 16<<10)
	os.Remove(filepath.Join(s.archiveDir(c.ID), c.segs[1].name()))
	s.lock.Close()
	if _, err := openStore(s.dir, s.segSize); err == nil || !strings.Contains(err.Error(), "archive") {
		t.Fatal(err)
	}
}

type recConn struct {
	nullConn
	writes int
	got    []byte
}

func (c *recConn) Write(b []byte) (int, error) {
	c.writes++
	c.got = append(c.got, b...)
	return len(b), nil
}
func (*recConn) SetWriteDeadline(time.Time) error { return nil }

func TestBurstIsJoinedInOrder(t *testing.T) {
	rec := &recConn{}
	c := newClient(rec, "", "")
	var want []byte
	for i := range 2000 {
		f := textFrame([]byte(strings.Repeat("x", i*7%6000) + fmt.Sprint(i)))
		want = append(want, f...)
		c.send(f)
	}
	shared := textFrame([]byte("shared"))
	c.send(shared)
	c.send(shared)
	want = append(append(want, shared...), shared...)
	if err := c.flush(); err != nil || !bytes.Equal(rec.got, want) {
		t.Fatal("stream differs", err)
	}
	if rec.writes >= 2000 {
		t.Fatal(rec.writes, "writes")
	}
}

func find(t *testing.T, s *Server, u *User, chat, q string) (ids []int64, more bool) {
	t.Helper()
	w := httptest.NewRecorder()
	r, _ := http.NewRequest("GET", "/api/search?"+url.Values{"q": {q}, "chat": {chat}}.Encode(), nil)
	s.search(w, r, u, "")
	var out struct {
		Hits []hit
		More bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, h := range out.Hits {
		ids = append(ids, h.M.ID)
	}
	return ids, out.More
}

func TestSearch(t *testing.T) {
	s, c, us := serverWith(t, 3000, 0, 16<<10)
	say := func(m *Msg) int64 {
		t.Helper()
		m.From = us[0].ID
		if ok, err := s.post(c.ID, us[0].ID, m); !ok || err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	quoted := say(&Msg{Text: `He said "Tom & Jerry <3" twice`})
	accent := say(&Msg{Text: "Zum GRÜNEN Äpfel-Markt"})
	hindi := say(&Msg{Text: "कल मिलते हैं"})
	file := say(&Msg{File: &File{ID: newID(), Name: "Budget 2026.csv"}})
	erased := say(&Msg{Text: "secretword"})
	for i := range 80 {
		say(&Msg{Text: fmt.Sprint("filler to push things into the archive ", strings.Repeat("abc ", 100), i)})
	}
	s.mu.Lock()
	err := s.deleteMsg(us[0].ID, &inbound{Chat: c.ID, Seq: erased})
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if n := segments(s, c); n[len(n)-1].last < erased {
		t.Fatal("test messages are not archived")
	}
	for q, want := range map[string][]int64{
		"NUMBER 2999":  {2999},
		`"tom`:         {quoted},
		"<3 & twice":   {quoted},
		"grünen äpfel": {accent},
		"मिलते":        {hindi},
		"budget csv":   {file},
		"secretword":   {},
		us[0].ID:       {}, // ids and JSON keys are not text
		"cid":          {},
		"budget zzz":   {},
	} {
		if got, _ := find(t, s, us[1], "", q); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%q: got %v, want %v", q, got, want)
		}
	}
	got, more := find(t, s, us[1], c.ID, "lorem")
	if len(got) != maxHits || !more || !slices.IsSortedFunc(got, func(a, b int64) int { return int(b - a) }) {
		t.Fatal(len(got), more)
	}
	stranger := &User{ID: newID()}
	if got, _ := find(t, s, stranger, c.ID, "lorem"); len(got) != 0 {
		t.Fatal("outsider can search")
	}
}

func TestPageAfter(t *testing.T) {
	s, c, us := serverWith(t, 1000, 0, 16<<10)
	for _, after := range []int64{-5, 0, 1, 49, 333, 940, 950, 999, 1000, 5000} {
		w := httptest.NewRecorder()
		r, _ := http.NewRequest("GET", fmt.Sprintf("/?chat=%s&after=%d", c.ID, after), nil)
		s.history(w, r, us[0], "")
		var p page
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		from := max(after, 0)
		if want := max(0, min(50, 1000-from)); int64(len(p.Msgs)) != want {
			t.Fatal("after", after, "got", len(p.Msgs), "want", want)
		}
		for i, m := range p.Msgs {
			if m.ID != from+int64(i)+1 {
				t.Fatal("after", after, "item", i, "is", m.ID)
			}
		}
	}
}

func TestExpireFiles(t *testing.T) {
	s, c, us := benchServer(t, 0, 0)
	var ids []string
	for i, days := range []int{0, 89, 91, 400} {
		id := newID()
		if _, err := s.saveUpload(c.ID, id, strings.NewReader("data")); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		os.Chtimes(s.filePath(c.ID, id), when, when)
		s.post(c.ID, us[0].ID, &Msg{From: us[0].ID, File: &File{ID: id, Name: fmt.Sprint(i, ".jpg")}})
		ids = append(ids, id)
	}
	old := time.Now().AddDate(-2, 0, 0)
	for _, p := range []string{s.logPath(c.ID), filepath.Join(s.dir, "state.json"), filepath.Join(s.filesDir(c.ID), "notes.txt")} {
		f, _ := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
		f.Close()
		os.Chtimes(p, old, old)
	}
	if n, err := s.expireFiles(90 * 24 * time.Hour); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	for i, id := range ids {
		if _, err := os.Stat(s.filePath(c.ID, id)); os.IsNotExist(err) != (i >= 2) {
			t.Fatal("file", i, err)
		}
	}
	for _, p := range []string{s.logPath(c.ID), filepath.Join(s.dir, "state.json"), filepath.Join(s.filesDir(c.ID), "notes.txt")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal("deleted something that is not an attachment:", err)
		}
	}
	b, err := s.historyPage(url.Values{"chat": {c.ID}}, us[0].ID)
	if err != nil || !strings.Contains(string(b), `"gone":[3,4]`) {
		t.Fatal(string(b), err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.deleteMsg(us[0].ID, &inbound{Chat: c.ID, Seq: 3}); err != nil {
		t.Fatal("deleting a message whose file expired:", err)
	}
}

func TestCertificateFollowsAddresses(t *testing.T) {
	dir := t.TempDir()
	l := &liveCert{dir: dir}
	if err := l.refresh(); err != nil {
		t.Fatal(err)
	}
	ca, caPair, err := readPair(filepath.Join(dir, "tls", "ca"))
	if err != nil {
		t.Fatal(err)
	}
	// As if the last certificate was made on another network.
	elsewhere := net.IPv4(192, 168, 77, 5)
	base := filepath.Join(dir, "tls", "server")
	err = writePair(base, &x509.Certificate{NotAfter: time.Now().AddDate(1, 0, 0), IPAddresses: []net.IP{elsewhere}}, ca, caPair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.refresh(); err != nil {
		t.Fatal(err)
	}
	pair, _ := l.get(nil)
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for _, ip := range append(localIPs(), elsewhere) {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: ip.String()}); err != nil {
			t.Error(ip, err)
		}
	}
	l.refresh()
	if again, _ := l.get(nil); !bytes.Equal(again.Certificate[0], pair.Certificate[0]) {
		t.Error("made a new certificate for no reason")
	}
}
