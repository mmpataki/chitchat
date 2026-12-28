package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *safeBuf) waitFor(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !strings.Contains(s.String(), want); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %q in:\n%s", want, s.String())
		}
	}
}

func account(t *testing.T, url, name string) *remote {
	t.Helper()
	r := &remote{Server: url}
	if err := r.init(); err != nil {
		t.Fatal(err)
	}
	res, err := r.post("/api/login", map[string]any{"name": name, "password": "password1", "signup": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Token = res.Cookies()[0].Value
	return r
}

func TestCommandLine(t *testing.T) {
	st, err := openStore(t.TempDir(), segmentSize)
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(st)
	s.maxUpload = 1 << 20
	web := httptest.NewServer(s.routes())
	defer web.Close()
	asha, bot := account(t, web.URL, "Asha"), account(t, web.URL, "bot")

	send := func(to, text, file string) {
		t.Helper()
		if err := asha.sendTo(to, text, file); err != nil {
			t.Fatal(err)
		}
	}
	send("BOT", "before listening", "") // starts the chat
	out := &safeBuf{}
	l := &listener{remote: bot, out: out, left: 65}
	done := make(chan error, 1)
	go func() { done <- l.run() }()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s.mu.Lock()
		n := len(s.clients)
		s.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("not listening")
		}
	}
	send("bot", "two\nlines \x1b[31mred", "")
	out.waitFor(t, " Asha: two\n      lines [31mred\n")

	// A second message with the same cid must not appear twice.
	for range 2 {
		if _, err := asha.sendText("bot", "once", "same-cid"); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "a b.txt")
	os.WriteFile(path, []byte("data"), 0o600)
	send("@bot", "", path)
	out.waitFor(t, "(file) a b.txt")
	if n := strings.Count(out.String(), ": once\n"); n != 1 {
		t.Fatalf("shown %d times", n)
	}
	if err := bot.sendTo("asha", "my own", ""); err != nil {
		t.Fatal(err)
	}

	// Cut the connection and send more than a page; it must all arrive, in order.
	s.mu.Lock()
	for c := range s.clients {
		c.conn.Close()
	}
	s.mu.Unlock()
	var want strings.Builder
	for i := range 62 {
		text := "m" + strings.Repeat("x", i)
		send("bot", text, "")
		want.WriteString("Asha: " + text + "\n")
	}
	select {
	case err := <-done: // stops by itself after 65 messages
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("still listening:\n" + out.String())
	}
	var got strings.Builder
	for _, line := range strings.SplitAfter(out.String(), "\n") {
		if i := strings.Index(line, "Asha: m"); i >= 0 {
			got.WriteString(line[i:])
		}
	}
	if got.String() != want.String() {
		t.Fatalf("got:\n%s", got.String())
	}
	if strings.Contains(out.String(), "before listening") || strings.Contains(out.String(), "my own") {
		t.Fatal("printed too much:\n" + out.String())
	}

	// A group with the same name as a person needs a prefix.
	var g struct{ ID string }
	if _, err := asha.post("/api/chat", map[string]any{"name": "Bot", "members": []string{s.userByName("bot").ID}}, &g); err != nil {
		t.Fatal(err)
	}
	for to, want := range map[string]string{"bot": "ambiguous", "nobody": "no group or person", "asha": "yourself", "#bot": "", "@bot": "", g.ID: ""} {
		err := asha.sendTo(to, "hi", "")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v", to, err)
		}
	}
	if err := asha.sendTo("#bot", strings.Repeat("x", maxText+1), ""); err == nil {
		t.Error("overlong text was accepted")
	}

	jout := &safeBuf{}
	j := &listener{remote: bot, out: jout, left: 1, json: true, chat: "#bot", seen: map[string]int64{g.ID: 0}}
	if err := j.run(); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(jout.String()), &m); err != nil || m["chat"] != "Bot" || m["from"] != "Asha" || m["text"] != "hi" {
		t.Fatal(jout.String(), err)
	}

	bot.Token = "wrong"
	if err := (&listener{remote: bot, out: out, left: -1}).run(); err != errLoggedOut {
		t.Fatal(err)
	}
}
