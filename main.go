// Command chat is a small self-hosted chat server: one binary, one data directory.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

//go:embed web
var web embed.FS

const (
	maxText     = 8000
	maxUsers    = 100
	sessionDays = 365
	pageSize    = 50
)

type Server struct {
	*Store
	clients   map[*client]bool
	q         queue
	fails     map[string]*failure
	invite    string
	maxUpload int64
	keepDays  int
	secure    bool
	caPath    string
}

func newServer(st *Store) *Server {
	s := &Server{Store: st, clients: map[*client]bool{}, fails: map[string]*failure{}}
	s.q.wake = make(chan struct{}, 1)
	go s.commitLoop()
	return s
}

type failure struct {
	n     int
	until time.Time
}

func main() {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		runCLI(os.Args[1], os.Args[2:])
		return
	}
	addr := flag.String("addr", ":8443", "address to listen on")
	dir := flag.String("data", "chat-data", "data directory")
	invite := flag.String("invite", "", "code required to create an account (default: anyone who can reach the server)")
	maxMB := flag.Int64("max-upload", 200, "largest upload, in MB")
	keep := flag.Int("keep-files", 90, "delete attachments after this many `days`; 0 keeps them forever")
	plain := flag.Bool("http", false, "serve plain HTTP, for use behind an HTTPS reverse proxy")
	cert := flag.String("cert", "", "TLS certificate file (default: self-made)")
	key := flag.String("key", "", "TLS key file")
	reset := flag.String("reset-password", "", "set a new random password for this `user` and exit (stop the server first)")
	flag.Parse()
	if flag.NArg() > 0 {
		log.Fatalf("unexpected argument %q (commands such as send come first)", flag.Arg(0))
	}
	if *keep < 0 {
		log.Fatal("-keep-files cannot be negative")
	}
	log.SetFlags(log.Ldate | log.Ltime)

	// Collect early and often: the live heap is tiny, so this costs next to nothing.
	debug.SetGCPercent(10)
	// Above this the runtime trades speed for memory. Measured with 10 users and
	// 30 groups: 1.4 MB less, for about 1.5 ms more per message.
	debug.SetMemoryLimit(4 << 20)
	runtime.GOMAXPROCS(1) // plenty for this load, and each extra one costs memory

	st, err := openStore(*dir, segmentSize)
	if err != nil {
		log.Fatal(err)
	}
	if *reset != "" {
		resetPassword(st, *reset)
		return
	}
	s := newServer(st)
	s.invite, s.maxUpload, s.secure = *invite, *maxMB<<20, !*plain
	s.keepDays = *keep

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	scheme := "http"
	if !*plain {
		scheme = "https"
		conf := &tls.Config{NextProtos: []string{"http/1.1"}}
		if *cert != "" {
			conf.Certificates = make([]tls.Certificate, 1)
			conf.Certificates[0], err = tls.LoadX509KeyPair(*cert, *key)
		} else {
			live := &liveCert{dir: *dir}
			if err = live.refresh(); err == nil {
				go live.watch(15 * time.Second)
			}
			conf.GetCertificate = live.get
			s.caPath = filepath.Join(*dir, "tls", "ca.crt")
		}
		if err != nil {
			log.Fatal(err)
		}
		ln = newMux(ln, conf)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	log.Printf("chat is running, data in %s", *dir)
	for _, ip := range localIPs() {
		log.Printf("  %s://%s", scheme, net.JoinHostPort(ip.String(), port))
	}

	srv := &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(quiet{}, "", 0),
	}
	go func() {
		for range time.Tick(2 * time.Second) {
			if err := s.flush(); err != nil {
				log.Print("saving state: ", err)
			}
		}
	}()
	if s.keepDays > 0 {
		log.Printf("  attachments are deleted after %d days (-keep-files)", s.keepDays)
		go func() {
			for {
				n, err := s.expireFiles(time.Duration(s.keepDays) * 24 * time.Hour)
				if err != nil {
					log.Print("deleting old attachments: ", err)
				}
				if n > 0 {
					log.Printf("deleted %d attachments older than %d days", n, s.keepDays)
				}
				time.Sleep(6 * time.Hour)
			}
		}()
	}
	go func() { // hand memory from bursts back to the system
		for range time.Tick(time.Minute) {
			debug.FreeOSMemory()
		}
	}()
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	s.flush()
	s.mu.Lock() // held until exit, so nothing changes after the final save
	if err := s.save(); err != nil {
		log.Fatal("saving state: ", err)
	}
}

// quiet hides the handshake errors every self-signed setup produces.
type quiet struct{}

func (quiet) Write(b []byte) (int, error) {
	if !strings.Contains(string(b), "TLS handshake error") {
		log.Print(strings.TrimSpace(string(b)))
	}
	return len(b), nil
}

func resetPassword(st *Store, name string) {
	u := st.userByName(name)
	if u == nil {
		log.Fatalf("no user named %q", name)
	}
	pw := newID()
	u.Salt, u.Hash = newPassword(pw)
	for k, v := range st.st.Sessions {
		if v.User == u.ID {
			delete(st.st.Sessions, k)
		}
	}
	if err := st.save(); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("New password for %s: %s\n", u.Name, pw)
}

// ---- HTTP ----

type httpErr struct {
	code int
	msg  string
}

func (e httpErr) Error() string { return e.msg }

func bad(msg string) error { return httpErr{http.StatusBadRequest, msg} }

var (
	errNoChat = httpErr{http.StatusNotFound, "No such chat"}
	errNoMsg  = httpErr{http.StatusNotFound, "That message is gone"}
)

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		var he httpErr
		if !errors.As(err, &he) {
			log.Print(err)
			he = httpErr{http.StatusInternalServerError, "Something went wrong on the server"}
		}
		w.WriteHeader(he.code)
		v = map[string]string{"error": he.msg}
	} else if v == nil {
		v = struct{}{}
	}
	json.NewEncoder(w).Encode(v)
}

func body(w http.ResponseWriter, r *http.Request, v any) error {
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(v) != nil {
		return bad("Malformed request")
	}
	return nil
}

func tokenKey(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

func (s *Server) auth(r *http.Request) (*User, string) {
	c, err := r.Cookie("session")
	if err != nil {
		return nil, ""
	}
	k := tokenKey(c.Value)
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.st.Sessions[k]
	if se == nil || se.Exp < time.Now().Unix() {
		return nil, ""
	}
	return s.st.Users[se.User], k
}

type authed func(w http.ResponseWriter, r *http.Request, u *User, sess string)

func (s *Server) need(h authed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, k := s.auth(r)
		if u == nil {
			reply(w, nil, httpErr{http.StatusUnauthorized, "Please log in"})
			return
		}
		h(w, r, u, k)
	}
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	for path, f := range map[string][2]string{
		"/{$}":           {"index.html", "text/html; charset=utf-8"},
		"/app.js":        {"app.js", "text/javascript; charset=utf-8"},
		"/text.js":       {"text.js", "text/javascript; charset=utf-8"},
		"/sw.js":         {"sw.js", "text/javascript; charset=utf-8"},
		"/style.css":     {"style.css", "text/css; charset=utf-8"},
		"/icon.svg":      {"icon.svg", "image/svg+xml"},
		"/manifest.json": {"manifest.json", "application/manifest+json"},
	} {
		b, err := web.ReadFile("web/" + f[0])
		if err != nil {
			panic(err)
		}
		sum := sha256.Sum256(b)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", f[1])
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Write(b)
		})
	}
	mux.HandleFunc("GET /ca.crt", func(w http.ResponseWriter, r *http.Request) {
		if s.caPath == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="chat-ca.crt"`)
		http.ServeFile(w, r, s.caPath)
	})
	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) {
		u, _ := s.auth(r)
		out := map[string]any{"invite": s.invite != "", "ca": s.caPath != "", "maxUpload": s.maxUpload, "keepDays": s.keepDays}
		if u != nil {
			out["id"] = u.ID
		}
		reply(w, out, nil)
	})
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.need(s.logout))
	mux.HandleFunc("POST /api/password", s.need(s.password))
	mux.HandleFunc("POST /api/chat", s.need(s.createChat))
	mux.HandleFunc("POST /api/chat/{id}", s.need(s.editChat))
	mux.HandleFunc("GET /api/history", s.need(s.history))
	mux.HandleFunc("GET /api/search", s.need(s.search))
	mux.HandleFunc("POST /api/upload", s.need(s.upload))
	mux.HandleFunc("GET /f/{chat}/{id}/{name}", s.need(s.download))
	mux.HandleFunc("GET /ws", s.need(s.handleWS))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Refuse cross-site requests: the cookie is only for our own pages.
		if o := r.Header.Get("Origin"); o != "" && (r.Method != "GET" || r.URL.Path == "/ws") {
			if u, err := url.Parse(o); err != nil || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; "+
			"media-src 'self' blob:; connect-src 'self'; manifest-src 'self'; worker-src 'self'; form-action 'self'; "+
			"frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

func validName(n string) bool {
	if l := utf8.RuneCountInString(n); l < 1 || l > 24 {
		return false
	}
	return !strings.ContainsFunc(n, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" _-.", r)
	})
}

func validPassword(p string) error {
	if len(p) < 8 || len(p) > 200 {
		return bad("Use a password of at least 8 characters")
	}
	return nil
}

// throttle blocks an address for a minute after 10 wrong guesses.
func (s *Server) throttle(ip string, failed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	f := s.fails[ip]
	if f != nil && now.After(f.until) {
		delete(s.fails, ip)
		f = nil
	}
	if failed {
		if f == nil {
			if len(s.fails) > 1000 {
				clear(s.fails)
			}
			f = &failure{}
			s.fails[ip] = f
		}
		f.n++
		f.until = now.Add(time.Minute)
	} else if f != nil && f.n >= 10 {
		return httpErr{http.StatusTooManyRequests, "Too many attempts, wait a minute"}
	}
	return nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name, Password, Invite string
		Signup                 bool
	}
	err := body(w, r, &in)
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		err = s.throttle(ip, false)
	}
	if err != nil {
		reply(w, nil, err)
		return
	}
	in.Name = strings.Join(strings.Fields(in.Name), " ")
	var uid string
	if in.Signup {
		uid, err = s.signup(in.Name, in.Password, in.Invite)
		if err != nil && err == error(errInvite) {
			s.throttle(ip, true)
		}
	} else {
		s.mu.Lock()
		var salt, hash []byte
		if u := s.userByName(in.Name); u != nil && len(in.Password) <= 200 {
			uid, salt, hash = u.ID, u.Salt, u.Hash
		}
		s.mu.Unlock()
		if !checkPassword(in.Password[:min(len(in.Password), 200)], salt, hash) || uid == "" {
			s.throttle(ip, true)
			err = httpErr{http.StatusForbidden, "Wrong name or password"}
		}
	}
	if err != nil {
		reply(w, nil, err)
		return
	}
	b := make([]byte, 32)
	rand.Read(b)
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.st.Sessions[tokenKey(tok)] = &Session{User: uid, Exp: time.Now().AddDate(0, 0, sessionDays).Unix()}
	s.trimSessions(uid)
	err = s.save()
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "session", Value: tok, Path: "/", MaxAge: sessionDays * 86400,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteStrictMode})
	reply(w, nil, err)
}

// trimSessions keeps the 20 newest sessions of a user.
func (s *Server) trimSessions(uid string) {
	var keys []string
	for k, v := range s.st.Sessions {
		if v.User == uid {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return int(s.st.Sessions[b].Exp - s.st.Sessions[a].Exp) })
	for _, k := range keys[min(len(keys), 20):] {
		delete(s.st.Sessions, k)
	}
}

var errInvite = httpErr{http.StatusForbidden, "Wrong invite code"}

func (s *Server) signup(name, pw, invite string) (string, error) {
	if s.invite != "" && tokenKey(invite) != tokenKey(s.invite) {
		return "", errInvite
	}
	if !validName(name) {
		return "", bad("Names can be 1–24 letters, digits, spaces, or . _ -")
	}
	if err := validPassword(pw); err != nil {
		return "", err
	}
	salt, hash := newPassword(pw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userByName(name) != nil {
		return "", bad("That name is taken")
	}
	if len(s.st.Users) >= maxUsers {
		return "", bad("This server is full")
	}
	u := &User{ID: newID(), Name: name, Salt: salt, Hash: hash}
	s.st.Users[u.ID] = u
	if err := s.save(); err != nil {
		delete(s.st.Users, u.ID)
		return "", err
	}
	s.toAll(map[string]any{"t": "user", "id": u.ID, "name": u.Name})
	return u.ID, nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, u *User, sess string) {
	s.mu.Lock()
	s.dropSessions(func(k string, _ *Session) bool { return k == sess })
	err := s.save()
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "session", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secure})
	reply(w, nil, err)
}

func (s *Server) dropSessions(match func(string, *Session) bool) {
	for k, v := range s.st.Sessions {
		if match(k, v) {
			delete(s.st.Sessions, k)
			for c := range s.clients {
				if c.sess == k {
					c.conn.Close()
				}
			}
		}
	}
}

func (s *Server) password(w http.ResponseWriter, r *http.Request, u *User, sess string) {
	var in struct{ Old, New string }
	err := body(w, r, &in)
	if err == nil {
		err = validPassword(in.New)
	}
	if err == nil {
		err = s.throttle(u.ID, false)
	}
	if err == nil {
		s.mu.Lock()
		salt, hash := u.Salt, u.Hash
		s.mu.Unlock()
		if len(in.Old) > 200 || !checkPassword(in.Old, salt, hash) {
			s.throttle(u.ID, true)
			err = httpErr{http.StatusForbidden, "Current password is wrong"}
		}
	}
	if err == nil {
		salt, hash := newPassword(in.New)
		s.mu.Lock()
		u.Salt, u.Hash = salt, hash
		s.dropSessions(func(k string, v *Session) bool { return v.User == u.ID && k != sess })
		err = s.save()
		s.mu.Unlock()
	}
	reply(w, nil, err)
}

// chat looks up a chat the user belongs to. Caller holds mu.
func (s *Server) chat(id, uid string) (*Chat, error) {
	if c := s.st.Chats[id]; c != nil && c.has(uid) {
		return c, nil
	}
	return nil, errNoChat
}

func groupName(n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if l := utf8.RuneCountInString(n); l < 1 || l > 40 {
		return "", bad("Give the group a name of up to 40 characters")
	}
	return n, nil
}

func (s *Server) createChat(w http.ResponseWriter, r *http.Request, u *User, _ string) {
	var in struct {
		User    string
		Name    string
		Members []string
	}
	if err := body(w, r, &in); err != nil {
		reply(w, nil, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &Chat{ID: newID(), Read: map[string]int64{}, Got: map[string]int64{}, Members: []string{u.ID}}
	if in.User != "" {
		if in.User == u.ID || s.st.Users[in.User] == nil {
			reply(w, nil, bad("No such person"))
			return
		}
		for _, x := range s.st.Chats {
			if x.DM && x.has(u.ID) && x.has(in.User) {
				reply(w, map[string]string{"id": x.ID}, nil)
				return
			}
		}
		c.DM = true
		c.Members = append(c.Members, in.User)
	} else {
		var err error
		if c.Name, err = groupName(in.Name); err != nil {
			reply(w, nil, err)
			return
		}
		s.addMembers(c, in.Members)
	}
	s.st.Chats[c.ID] = c
	if err := s.save(); err != nil {
		delete(s.st.Chats, c.ID)
		reply(w, nil, err)
		return
	}
	s.toChat(c, map[string]any{"t": "chat", "chat": s.view(c, "")})
	if !c.DM {
		s.system(c, u, "created the group")
	}
	reply(w, map[string]string{"id": c.ID}, nil)
}

func (s *Server) addMembers(c *Chat, ids []string) (names []string) {
	for _, id := range ids {
		if m := s.st.Users[id]; m != nil && !c.has(id) {
			c.Members = append(c.Members, id)
			c.Read[id], c.Got[id] = c.seq, c.seq // history from before joining is not unread
			names = append(names, m.Name)
		}
	}
	return
}

func (s *Server) editChat(w http.ResponseWriter, r *http.Request, u *User, _ string) {
	var in struct {
		Name  string
		Add   []string
		Leave bool
	}
	if err := body(w, r, &in); err != nil {
		reply(w, nil, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.chat(r.PathValue("id"), u.ID)
	if err == nil && c.DM {
		err = bad("Not a group")
	}
	if err != nil {
		reply(w, nil, err)
		return
	}
	var note string
	switch {
	case in.Leave:
		note = "left"
		c.Members = slices.DeleteFunc(c.Members, func(m string) bool { return m == u.ID })
		delete(c.Read, u.ID)
		delete(c.Got, u.ID)
		s.toUser(u.ID, map[string]any{"t": "gone", "chat": c.ID})
		if len(c.Members) == 0 {
			s.dropChat(c.ID)
			reply(w, nil, s.save())
			return
		}
	case len(in.Add) > 0:
		names := s.addMembers(c, in.Add)
		if len(names) == 0 {
			reply(w, nil, nil)
			return
		}
		note = "added " + strings.Join(names, ", ")
	default:
		n, err := groupName(in.Name)
		if err != nil {
			reply(w, nil, err)
			return
		}
		c.Name = n
		note = "renamed the group to “" + n + "”"
	}
	err = s.save()
	s.toChat(c, map[string]any{"t": "chat", "chat": s.view(c, "")})
	s.system(c, u, note)
	reply(w, nil, err)
}

func (s *Server) history(w http.ResponseWriter, r *http.Request, u *User, _ string) {
	b, err := s.historyPage(r.URL.Query(), u.ID)
	if err != nil {
		reply(w, nil, err)
		return
	}
	// Written without the lock: a phone on bad Wi-Fi must not hold up the others.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

func (s *Server) historyPage(q url.Values, uid string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.chat(q.Get("chat"), uid)
	if err != nil {
		return nil, err
	}
	end, n := c.size, int64(pageSize)
	if after, e := strconv.ParseInt(q.Get("after"), 10, 64); e == nil { // the page following this message
		upto := min(max(after, 0)+n, c.seq)
		if n = upto - max(after, 0); n <= 0 {
			return []byte(`{"msgs":[],"before":0,"reacts":{},"gone":[]}`), nil
		}
		_, at, err := s.find(c, upto)
		if err != nil {
			return nil, err
		}
		end = c.base + at.end
		if at.seg >= 0 {
			end = c.segs[at.seg].start + at.end
		}
	} else if id, e := strconv.ParseInt(q.Get("id"), 10, 64); e == nil { // everything before this message
		_, at, err := s.find(c, id)
		if err != nil {
			return nil, err
		}
		end = c.base + at.start
		if at.seg >= 0 {
			end = c.segs[at.seg].start + at.start
		}
	} else if b, e := strconv.ParseInt(q.Get("before"), 10, 64); e == nil && b > 0 && b < end {
		end = b
	}
	lines, before, err := s.page(c, end, int(n))
	if err != nil {
		return nil, err
	}
	msgs := make([]json.RawMessage, 0, len(lines))
	var first, last int64
	for _, l := range lines {
		// Skips a line cut by a made-up cursor, or damaged by power loss.
		id, err := lineID(l)
		if err != nil || !json.Valid(l) {
			continue
		}
		if len(msgs) == 0 {
			first = id
		}
		last = id
		msgs = append(msgs, l)
	}
	reacts, err := s.reactions(c, first, last)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"msgs": msgs, "before": before, "reacts": reacts, "gone": s.goneFiles(c.ID, msgs)})
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request, u *User, _ string) {
	q := r.URL.Query()
	chat, cid := q.Get("chat"), q.Get("cid")
	s.mu.Lock()
	_, err := s.chat(chat, u.ID)
	s.mu.Unlock()
	if err == nil && r.ContentLength > s.maxUpload {
		err = httpErr{http.StatusRequestEntityTooLarge, fmt.Sprintf("Files can be up to %d MB", s.maxUpload>>20)}
	}
	if err == nil && len(cid) > 40 {
		err = bad("Malformed request")
	}
	if err != nil {
		w.Header().Set("Connection", "close")
		reply(w, nil, err)
		return
	}
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\`, r) {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(q.Get("name"), "_"))
	if rs := []rune(name); len(rs) > 150 {
		name = string(rs[len(rs)-150:]) // keep the extension
	}
	if strings.Trim(name, ". ") == "" {
		name = "file"
	}
	f := &File{ID: newID(), Name: name, Voice: q.Get("voice") != ""}
	f.Dur, _ = strconv.ParseFloat(q.Get("dur"), 64)
	if !(f.Dur > 0 && f.Dur < 1e6) {
		f.Dur = 0
	}
	f.W, _ = strconv.Atoi(q.Get("w"))
	f.H, _ = strconv.Atoi(q.Get("h"))
	if f.W < 1 || f.H < 1 || f.W > 1e5 || f.H > 1e5 {
		f.W, f.H = 0, 0
	}
	f.Size, err = s.saveUpload(chat, f.ID, http.MaxBytesReader(w, r.Body, s.maxUpload))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			err = httpErr{http.StatusRequestEntityTooLarge, fmt.Sprintf("Files can be up to %d MB", s.maxUpload>>20)}
		} else if r.Context().Err() != nil {
			return // sender went away
		}
		reply(w, nil, err)
		return
	}
	posted, err := s.post(chat, u.ID, &Msg{From: u.ID, File: f, Cid: cid})
	if !posted {
		os.Remove(filepath.Join(s.dir, "files", chat, f.ID))
	}
	reply(w, nil, err)
}

// Only types that cannot run script are shown inline; everything else downloads.
var inlineTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".wav": "audio/wav",
	".flac": "audio/flac", ".aac": "audio/aac", ".weba": "audio/webm",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".m4v": "video/mp4",
}

func (s *Server) download(w http.ResponseWriter, r *http.Request, u *User, _ string) {
	chat, id, name := r.PathValue("chat"), r.PathValue("id"), r.PathValue("name")
	s.mu.Lock()
	_, err := s.chat(chat, u.ID)
	s.mu.Unlock()
	if err != nil || !isID(id) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(s.dir, "files", chat, id))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	ct, inline := inlineTypes[strings.ToLower(filepath.Ext(name))]
	disp := "inline"
	if !inline || r.URL.Query().Has("dl") {
		disp = "attachment"
	}
	if !inline {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": name}))
	h.Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'; sandbox")
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// ---- live updates; functions here expect mu to be held unless they say otherwise ----

type inbound struct {
	T    string `json:"t"`
	Chat string `json:"chat"`
	Text string `json:"text"`
	Cid  string `json:"cid"`
	Seq  int64  `json:"seq"`
}

func (s *Server) inbound(c *client, in *inbound) {
	if in.T == "send" { // may wait for earlier messages, so it must not hold the lock
		s.sendText(c, in)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch in.T {
	case "read":
		ch, err := s.chat(in.Chat, c.user)
		if err == nil && in.Seq > ch.Read[c.user] && in.Seq <= ch.seq {
			ch.Read[c.user] = in.Seq
			s.dirty = true
			s.toUser(c.user, map[string]any{"t": "read", "chat": ch.ID, "seq": in.Seq})
			ch.Got[c.user] = max(ch.Got[c.user], in.Seq)
			s.marks(ch, c.user)
		}
	case "got":
		ch, err := s.chat(in.Chat, c.user)
		if err == nil && in.Seq > ch.Got[c.user] && in.Seq <= ch.seq {
			ch.Got[c.user] = in.Seq
			s.dirty = true
			s.marks(ch, c.user)
		}
	case "del":
		if err := s.deleteMsg(c.user, in); err != nil {
			s.complain(c, err)
		}
	case "react":
		if err := s.react(c.user, in); err != nil {
			s.complain(c, err)
		}
	case "typing":
		if ch, err := s.chat(in.Chat, c.user); err == nil {
			s.fanout(map[string]any{"t": "typing", "chat": ch.ID, "user": c.user},
				func(u string) bool { return u != c.user && ch.has(u) })
		}
	}
}

// marks tells the other members how far uid has received and read.
func (s *Server) marks(c *Chat, uid string) {
	s.fanout(map[string]any{"t": "marks", "chat": c.ID, "user": uid, "got": c.Got[uid], "read": c.Read[uid]},
		func(u string) bool { return u != uid && c.has(u) })
}

// sendText queues a message without waiting for the disk, so that several from
// one person can share a sync too. The caller must not hold mu.
func (s *Server) sendText(c *client, in *inbound) {
	finish := func(err error) {
		out := map[string]any{"t": "reject", "chat": in.Chat, "cid": in.Cid}
		var he httpErr
		switch {
		case err == nil:
			return // the broadcast is the confirmation
		case err == errDup:
			out = map[string]any{"t": "ack", "cid": in.Cid}
		case errors.As(err, &he):
			out["error"] = he.msg
		default:
			log.Print(err)
			out["error"] = "The server could not save this message"
		}
		b, _ := json.Marshal(out)
		c.send(textFrame(b))
	}
	text := strings.TrimRight(strings.Trim(in.Text, "\r\n"), " \t\r\n")
	if text == "" || utf8.RuneCountInString(text) > maxText || len(in.Cid) > 40 {
		finish(bad("Message is empty or too long"))
		return
	}
	s.mu.Lock()
	ch, err := s.chat(in.Chat, c.user)
	s.mu.Unlock()
	if err != nil {
		finish(err)
		return
	}
	c.saving <- struct{}{}
	s.enqueue(&pending{c: ch, m: &Msg{From: c.user, Text: text, Cid: in.Cid}, done: func(err error) {
		<-c.saving
		finish(err)
	}})
}

func (s *Server) complain(c *client, err error) {
	var he httpErr
	if !errors.As(err, &he) {
		log.Print(err)
		he.msg = "Something went wrong on the server"
	}
	b, _ := json.Marshal(map[string]any{"t": "error", "error": he.msg})
	c.send(textFrame(b))
}

func (s *Server) deleteMsg(uid string, in *inbound) error {
	c, err := s.chat(in.Chat, uid)
	if err != nil {
		return err
	}
	m, at, err := s.find(c, in.Seq)
	if err != nil {
		return err
	}
	if m.From != uid || m.Sys {
		return httpErr{http.StatusForbidden, "You can only delete your own messages"}
	}
	if m.Del {
		return nil
	}
	err = s.erase(c, m, at)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		s.toChat(c, map[string]any{"t": "del", "chat": c.ID, "id": m.ID})
		return nil
	}
	return err
}

func (s *Server) react(uid string, in *inbound) error {
	// Emoji only: nothing in ASCII, no spaces or control characters.
	if len(in.Text) > 40 || !utf8.ValidString(in.Text) || strings.ContainsFunc(in.Text, func(r rune) bool {
		return r < 0x80 || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.IsLetter(r)
	}) {
		return bad("That is not an emoji")
	}
	c, err := s.chat(in.Chat, uid)
	if err != nil {
		return err
	}
	m, _, err := s.find(c, in.Seq)
	if err != nil {
		return err
	}
	if m.Del || m.Sys {
		return errNoMsg
	}
	if err := s.setReaction(c, m.ID, uid, in.Text); err != nil {
		return err
	}
	s.toChat(c, map[string]any{"t": "react", "chat": c.ID, "id": m.ID, "user": uid, "emoji": in.Text, "author": m.From})
	return nil
}

// post stores and broadcasts a message, returning once it is safely on disk.
// It reports whether the message was written: a resend of one already stored is
// a success that writes nothing. The caller must not hold mu.
func (s *Server) post(chat, uid string, m *Msg) (bool, error) {
	s.mu.Lock()
	c, err := s.chat(chat, uid)
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	done := make(chan error, 1)
	s.enqueue(&pending{c: c, m: m, done: func(err error) { done <- err }})
	switch err := <-done; err {
	case nil:
		return true, nil
	case errDup:
		return false, nil
	default:
		return false, err
	}
}

func (s *Server) system(c *Chat, u *User, text string) {
	s.enqueue(&pending{c: c, m: &Msg{From: u.ID, Text: text, Sys: true}})
}

// view is a chat as sent to clients; uid selects whose read marker to include.
func (s *Server) view(c *Chat, uid string) map[string]any {
	v := map[string]any{"id": c.ID, "name": c.Name, "dm": c.DM, "members": c.Members, "last": c.last, "seq": c.seq,
		"gots": c.Got, "reads": c.Read}
	if uid != "" {
		v["read"] = c.Read[uid]
	}
	return v
}

func (s *Server) snapshot(uid string) []byte {
	users := map[string]string{}
	for _, u := range s.st.Users {
		users[u.ID] = u.Name
	}
	chats := []any{}
	for _, c := range s.st.Chats {
		if c.has(uid) {
			chats = append(chats, s.view(c, uid))
		}
	}
	b, _ := json.Marshal(map[string]any{"t": "init", "me": uid, "users": users, "chats": chats})
	return b
}

func (s *Server) presence() {
	on := map[string]bool{}
	for c := range s.clients {
		on[c.user] = true
	}
	ids := make([]string, 0, len(on))
	for id := range on {
		ids = append(ids, id)
	}
	s.toAll(map[string]any{"t": "online", "ids": ids})
}

func (s *Server) fanout(v any, want func(uid string) bool) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Print(err)
		return
	}
	b = textFrame(b)
	for c := range s.clients {
		if want(c.user) {
			c.send(b)
		}
	}
}

func (s *Server) toAll(v any)              { s.fanout(v, func(string) bool { return true }) }
func (s *Server) toUser(uid string, v any) { s.fanout(v, func(u string) bool { return u == uid }) }
func (s *Server) toChat(c *Chat, v any)    { s.fanout(v, c.has) }
