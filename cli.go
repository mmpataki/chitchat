package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The command line client: chat login, chat send, chat listen.

const cliHelp = `Usage:
  chat [options]                         run the server (chat -h lists the options)
  chat login [-server URL] [-new] NAME   log in once; the other commands reuse it
  chat send CHAT [-file PATH] [TEXT]     send TEXT, or standard input if there is none
  chat listen [-json] [-n N] [-chat CHAT] [-mine]
                                         print messages as they arrive

CHAT is a group or a person. If both have that name, use #group or @person.
The login is kept in ~/.chitchat, or in the file named by $CHITCHAT_LOGIN.
`

func runCLI(cmd string, args []string) {
	var err error
	switch cmd {
	case "login":
		err = cliLogin(args)
	case "send":
		err = cliSend(args)
	case "listen":
		err = cliListen(args)
	case "help":
		fmt.Print(cliHelp)
	default:
		fmt.Fprintf(os.Stderr, "chat: unknown command %q\n%s", cmd, cliHelp)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "chat:", err)
		os.Exit(1)
	}
}

func cliFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, cliHelp, "\nOptions of chat ", name, ":\n")
		fs.PrintDefaults()
	}
	return fs
}

func usage(fs *flag.FlagSet) {
	fs.Usage()
	os.Exit(2)
}

// ---- connection ----

var errLoggedOut = errors.New("not logged in, run: chat login NAME")

// remote is a server and a login on it, as saved by chat login.
type remote struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	CA     []byte `json:"ca,omitempty"` // set if the server made its own certificate

	hc *http.Client
}

func loginPath() (string, error) {
	if p := os.Getenv("CHITCHAT_LOGIN"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".chitchat"), err
}

func loadRemote() (*remote, error) {
	p, err := loginPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errLoggedOut
	}
	if err != nil {
		return nil, err
	}
	r := &remote{}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return r, r.init()
}

func (r *remote) save() error {
	p, err := loginPath()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(r)
	tmp := p + ".tmp"
	os.Remove(tmp) // so that the new file gets the mode below
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (r *remote) tls() *tls.Config {
	conf := &tls.Config{NextProtos: []string{"http/1.1"}}
	if r.CA != nil {
		conf.RootCAs = x509.NewCertPool()
		if c, err := x509.ParseCertificate(r.CA); err == nil {
			conf.RootCAs.AddCert(c)
		}
	}
	return conf
}

func (r *remote) init() error {
	if !strings.Contains(r.Server, "://") {
		r.Server = "https://" + r.Server
	}
	r.Server = strings.TrimRight(r.Server, "/")
	u, err := url.Parse(r.Server)
	if err != nil || u.Host == "" || u.Path != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%q is not a server address like https://192.168.1.5:8443", r.Server)
	}
	r.hc = &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       r.tls(),
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return nil
}

func (r *remote) do(method, path string, body io.Reader, size int64, out any) (*http.Response, error) {
	req, err := http.NewRequest(method, r.Server+path, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	if r.Token != "" {
		req.AddCookie(&http.Cookie{Name: "session", Value: r.Token})
	}
	res, err := r.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if err := answer(res); err != nil {
		return nil, err
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			return nil, fmt.Errorf("unexpected answer from %s: %w", r.Server, err)
		}
	}
	return res, nil
}

func (r *remote) post(path string, in, out any) (*http.Response, error) {
	b, _ := json.Marshal(in)
	return r.do("POST", path, bytes.NewReader(b), int64(len(b)), out)
}

// answer turns a refusal by the server into an error.
func answer(res *http.Response) error {
	switch {
	case res.StatusCode < 300:
		return nil
	case res.StatusCode < 400:
		return httpErr{res.StatusCode, "the server redirects to " + res.Header.Get("Location") + ", use that address"}
	case res.StatusCode == http.StatusUnauthorized:
		return errLoggedOut
	}
	var e struct{ Error string }
	json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&e)
	if e.Error == "" {
		e.Error = "the server answered " + res.Status
	}
	return httpErr{res.StatusCode, e.Error}
}

// lasting reports whether trying again cannot help.
func lasting(err error) bool {
	var he httpErr
	var ce *tls.CertificateVerificationError
	return err == errLoggedOut || errors.As(err, &ce) || errors.As(err, &he) && he.code < 500
}

type cliChat struct {
	ID      string
	Name    string
	DM      bool
	Members []string
	Seq     int64
	Read    int64
}

// event is anything the server sends. Chat is an id or a whole chat, depending on T.
type event struct {
	T     string
	Me    string
	Users map[string]string
	Chats []*cliChat
	Chat  json.RawMessage
	M     *Msg
	ID    json.RawMessage
	Name  string
	Cid   string
	Error string
}

// live is an open WebSocket and what it has told us so far.
type live struct {
	conn  net.Conn
	r     *bufio.Reader
	me    string
	users map[string]string
	chats map[string]*cliChat
}

func (r *remote) connect() (*live, error) {
	u, err := url.Parse(r.Server)
	if err != nil {
		return nil, err
	}
	addr, d := u.Host, &net.Dialer{Timeout: 10 * time.Second}
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), u.Scheme) // "https" and "http" are port names too
	}
	var conn net.Conn
	if u.Scheme == "https" {
		conn, err = tls.DialWithDialer(d, "tcp", addr, r.tls())
	} else {
		conn, err = d.Dial("tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	l := &live{conn: conn, r: bufio.NewReader(conn)}
	if err := l.hello(r, u.Host); err != nil {
		conn.Close()
		return nil, err
	}
	return l, nil
}

func (l *live) hello(r *remote, host string) error {
	key := make([]byte, 16)
	rand.Read(key)
	l.conn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := fmt.Fprintf(l.conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\nCookie: session=%s\r\n\r\n",
		host, base64.StdEncoding.EncodeToString(key), r.Token); err != nil {
		return err
	}
	res, err := http.ReadResponse(l.r, nil)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		defer res.Body.Close()
		if err := answer(res); err != nil {
			return err
		}
		return httpErr{http.StatusBadRequest, r.Server + " is not a chitchat server"}
	}
	l.conn.SetDeadline(time.Time{})
	for {
		e, err := l.next()
		if err != nil {
			return err
		}
		if e.T == "init" {
			l.me, l.users, l.chats = e.Me, e.Users, map[string]*cliChat{}
			for _, c := range e.Chats {
				l.chats[c.ID] = c
			}
			return nil
		}
	}
}

// next returns the next event, answering pings and keeping names up to date.
func (l *live) next() (*event, error) {
	for {
		// The server pings every 25 s, so a longer silence means the connection is dead.
		l.conn.SetReadDeadline(time.Now().Add(3 * pingEach))
		var h [8]byte
		if _, err := io.ReadFull(l.r, h[:2]); err != nil {
			return nil, err
		}
		op, n := h[0], uint64(h[1])
		switch n {
		case 126:
			if _, err := io.ReadFull(l.r, h[:2]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(h[:2]))
		case 127:
			if _, err := io.ReadFull(l.r, h[:8]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(h[:8])
		}
		if op != 0x81 || n > 16<<20 { // our server sends only whole text messages
			return nil, errors.New("unexpected data from the server")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(l.r, b); err != nil {
			return nil, err
		}
		e := &event{}
		if err := json.Unmarshal(b, e); err != nil {
			return nil, err
		}
		switch e.T {
		case "ping":
			if err := l.send(map[string]any{"t": "pong"}); err != nil {
				return nil, err
			}
			continue
		case "user":
			var id string
			json.Unmarshal(e.ID, &id)
			l.users[id] = e.Name
		case "chat":
			c := &cliChat{}
			if json.Unmarshal(e.Chat, c) == nil {
				l.chats[c.ID] = c
			}
		case "gone":
			delete(l.chats, e.chatID())
		}
		return e, nil
	}
}

func (e *event) chatID() (id string) {
	json.Unmarshal(e.Chat, &id)
	return
}

func (l *live) send(v any) error {
	p, _ := json.Marshal(v)
	b := textFrame(p)
	head := len(b) - len(p)
	b[1] |= 0x80 // clients must mask
	var mask [4]byte
	rand.Read(mask[:])
	out := append(append(make([]byte, 0, len(b)+4), b[:head]...), mask[:]...)
	for i, c := range p {
		out = append(out, c^mask[i&3])
	}
	l.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_, err := l.conn.Write(out)
	return err
}

func (l *live) user(id string) string {
	if n := l.users[id]; n != "" {
		return n
	}
	return "Someone"
}

// title is the group's name, or the other person's in a direct chat.
func (l *live) title(c *cliChat) string {
	if !c.DM {
		return c.Name
	}
	for _, m := range c.Members {
		if m != l.me {
			return l.user(m)
		}
	}
	return "Someone"
}

// find looks up a chat by name or id. If there is no chat with that person yet,
// it returns the person's id instead.
func (l *live) find(want string) (chat, person string, err error) {
	if l.chats[want] != nil {
		return want, "", nil
	}
	name, groups, people := want, true, true
	if strings.HasPrefix(want, "#") {
		name, people = want[1:], false
	} else if strings.HasPrefix(want, "@") {
		name, groups = want[1:], false
	}
	found := 0
	if groups {
		for id, c := range l.chats {
			if !c.DM && strings.EqualFold(c.Name, name) {
				chat = id
				found++
			}
		}
	}
	if people {
		for id, n := range l.users {
			if strings.EqualFold(n, name) {
				if id == l.me {
					return "", "", fmt.Errorf("you are logged in as %s, and cannot chat with yourself", n)
				}
				person = id
				found++
			}
		}
	}
	switch {
	case found == 0:
		return "", "", fmt.Errorf("no group or person called %q", want)
	case found > 1:
		return "", "", fmt.Errorf("%q is ambiguous, use #group, @person, or the chat id that listen -json prints", want)
	}
	if person != "" {
		for id, c := range l.chats {
			if c.DM && (c.Members[0] == person || c.Members[1] == person) {
				return id, "", nil
			}
		}
	}
	return chat, person, nil
}

// ---- login ----

func cliLogin(args []string) error {
	fs := cliFlags("login")
	r := &remote{}
	fs.StringVar(&r.Server, "server", "https://127.0.0.1:8443", "address of the server")
	signup := fs.Bool("new", false, "create the account")
	invite := fs.String("invite", "", "invite code, if the server asks for one to create an account")
	trust := fs.Bool("trust", false, "accept the server's own certificate without asking")
	fs.Parse(args)
	if fs.NArg() != 1 {
		usage(fs)
	}
	if err := r.init(); err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	_, err := r.do("GET", "/api/me", nil, 0, nil)
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		if err = r.fetchCA(in, *trust); err == nil {
			_, err = r.do("GET", "/api/me", nil, 0, nil)
		}
	}
	if err != nil {
		return err
	}
	pw := os.Getenv("CHITCHAT_PASSWORD")
	if pw == "" {
		if pw, err = askPassword(in); err != nil {
			return err
		}
	}
	res, err := r.post("/api/login", map[string]any{"name": fs.Arg(0), "password": pw, "signup": *signup, "invite": *invite}, nil)
	if err != nil {
		return err
	}
	for _, c := range res.Cookies() {
		if c.Name == "session" {
			r.Token = c.Value
		}
	}
	if err := r.save(); err != nil {
		return err
	}
	p, _ := loginPath()
	fmt.Fprintf(os.Stderr, "Logged in to %s as %s. Saved in %s; keep that file private.\n", r.Server, fs.Arg(0), p)
	return nil
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// fetchCA gets the certificate the server made for itself. Nothing vouches for
// it on the first visit, so unless the server is this computer, the user decides.
func (r *remote) fetchCA(in *bufio.Reader, trust bool) error {
	hc := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	res, err := hc.Get(r.Server + "/ca.crt")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return err
	}
	block, _ := pem.Decode(b)
	if res.StatusCode != http.StatusOK || block == nil {
		return errors.New("the server's certificate is not trusted by this computer")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return err
	}
	u, _ := url.Parse(r.Server)
	ip := net.ParseIP(u.Hostname())
	if !trust && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		sum := sha256.Sum256(block.Bytes)
		fmt.Fprintf(os.Stderr, "%s uses its own certificate, with SHA-256 fingerprint\n  %x\n"+
			"To check it, run this on the server: openssl x509 -in chat-data/tls/ca.crt -outform der | sha256sum\n", r.Server, sum)
		if !isTerminal(os.Stdin) {
			return errors.New("certificate not accepted; add -trust to accept it")
		}
		fmt.Fprint(os.Stderr, "Trust it? [y/N] ")
		if line, _ := in.ReadString('\n'); !strings.EqualFold(strings.TrimSpace(line), "y") {
			return errors.New("certificate not accepted")
		}
	}
	r.CA = block.Bytes
	return r.init()
}

func askPassword(in *bufio.Reader) (string, error) {
	if isTerminal(os.Stdin) {
		fmt.Fprint(os.Stderr, "Password: ")
		stty := func(arg string) { // not on Windows, where the password stays visible
			c := exec.Command("stty", arg)
			c.Stdin = os.Stdin
			c.Run()
		}
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		go func() {
			<-sig
			stty("echo")
			os.Exit(130)
		}()
		stty("-echo")
		defer func() {
			stty("echo")
			signal.Reset(os.Interrupt)
			fmt.Fprintln(os.Stderr)
		}()
	}
	line, err := in.ReadString('\n')
	if line = strings.TrimRight(line, "\r\n"); line == "" {
		if err == nil || err == io.EOF {
			err = errors.New("no password given")
		}
		return "", err
	}
	return line, nil
}

// ---- send ----

func cliSend(args []string) error {
	fs := cliFlags("send")
	file := fs.String("file", "", "attach this file")
	fs.Parse(args)
	if fs.NArg() == 0 {
		usage(fs)
	}
	to := fs.Arg(0)
	fs.Parse(fs.Args()[1:]) // options may also follow the chat
	text := strings.Join(fs.Args(), " ")
	if fs.NArg() == 0 && *file == "" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		text = string(b)
	}
	r, err := loadRemote()
	if err != nil {
		return err
	}
	return r.sendTo(to, text, *file)
}

func (r *remote) sendTo(to, text, file string) error {
	text = strings.TrimSpace(strings.ToValidUTF8(text, "\uFFFD"))
	if text == "" && file == "" {
		return errors.New("nothing to send")
	}
	if n := utf8.RuneCountInString(text); n > maxText {
		return fmt.Errorf("the text has %d characters and the limit is %d; send it with -file", n, maxText)
	}
	var f *os.File
	var size int64
	if file != "" { // checked first, so that a wrong path sends nothing
		var err error
		if f, err = os.Open(file); err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", file)
		}
		size = st.Size()
	}
	// The server recognises a repeated cid, so trying again cannot send twice.
	cid := randomHex(12)
	var chat string
	var err error
	for start := time.Now(); ; time.Sleep(time.Second) {
		if chat, err = r.sendText(to, text, cid); err == nil || lasting(err) || time.Since(start) > 15*time.Second {
			break
		}
	}
	if err != nil || f == nil {
		return err
	}
	q := url.Values{"chat": {chat}, "name": {filepath.Base(file)}, "cid": {randomHex(12)}}
	var body io.Reader = f
	if size == 0 {
		body = nil
	}
	_, err = r.do("POST", "/api/upload?"+q.Encode(), body, size, nil)
	return err
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// refused is a final no from the server to one message.
func refused(msg string) error { return httpErr{http.StatusBadRequest, msg} }

// sendText returns once the server has the text on disk. It also finds the
// chat, or starts it, so it is used even if there is only a file to send.
func (r *remote) sendText(to, text, cid string) (string, error) {
	l, err := r.connect()
	if err != nil {
		return "", err
	}
	defer l.conn.Close()
	chat, person, err := l.find(to)
	if err != nil {
		return "", refused(err.Error())
	}
	if person != "" {
		var out struct{ ID string }
		if _, err := r.post("/api/chat", map[string]string{"user": person}, &out); err != nil {
			return "", err
		}
		chat = out.ID
	}
	if text == "" {
		return chat, nil
	}
	if err := l.send(map[string]any{"t": "send", "chat": chat, "text": text, "cid": cid}); err != nil {
		return "", err
	}
	for {
		e, err := l.next()
		switch {
		case err != nil:
			return "", err
		case e.T == "msg" && e.M != nil && e.M.Cid == cid, e.T == "ack" && e.Cid == cid:
			return chat, nil
		case e.T == "reject" && e.Cid == cid:
			return "", refused(e.Error)
		}
	}
}

// ---- listen ----

type listener struct {
	*remote
	out  io.Writer
	json bool
	mine bool
	chat string // only this one, as typed by the user
	left int    // messages until done; negative means no limit

	only string           // its id, once known
	seen map[string]int64 // newest message handled in each chat; nil before the first connection
}

func cliListen(args []string) error {
	fs := cliFlags("listen")
	l := &listener{out: os.Stdout}
	fs.BoolVar(&l.json, "json", false, "print one JSON object per message")
	fs.BoolVar(&l.mine, "mine", false, "include messages sent by this account")
	fs.StringVar(&l.chat, "chat", "", "only this group or person")
	fs.IntVar(&l.left, "n", 0, "exit after this many messages (default: never)")
	fs.Parse(args)
	if fs.NArg() != 0 || l.left < 0 {
		usage(fs)
	}
	if l.left == 0 {
		l.left = -1
	}
	var err error
	if l.remote, err = loadRemote(); err != nil {
		return err
	}
	return l.run()
}

func (l *listener) run() error {
	wait := time.Second
	for {
		began := time.Now()
		err := l.once()
		if err == nil || lasting(err) {
			return err
		}
		if time.Since(began) > time.Minute {
			wait = time.Second
		}
		fmt.Fprintf(os.Stderr, "chat: disconnected (%v), trying again\n", err)
		time.Sleep(wait)
		wait = min(wait*2, 10*time.Second)
	}
}

// once listens until the connection breaks. It returns nil when done.
func (l *listener) once() error {
	c, err := l.connect()
	if err != nil {
		return err
	}
	defer c.conn.Close()
	if l.chat != "" && l.only == "" {
		id, person, err := c.find(l.chat)
		if err != nil {
			return refused(err.Error())
		}
		if person != "" { // no chat with them yet: start it, so there is one to wait for
			var out struct{ ID string }
			if _, err := l.post("/api/chat", map[string]string{"user": person}, &out); err != nil {
				return err
			}
			id = out.ID
		}
		l.only = id
	}
	if l.seen == nil { // start with what arrives from now on
		l.seen = map[string]int64{}
		for id, ch := range c.chats {
			l.seen[id] = ch.Seq
		}
		fmt.Fprintf(os.Stderr, "Listening as %s\n", c.user(c.me))
	}
	for id, ch := range c.chats { // what arrived while disconnected
		if done, err := l.catchUp(c, id, ch); done || err != nil {
			return err
		}
	}
	for {
		e, err := c.next()
		if err != nil {
			return err
		}
		switch e.T {
		case "chat":
			ch := &cliChat{}
			if json.Unmarshal(e.Chat, ch) == nil {
				if _, ok := l.seen[ch.ID]; !ok {
					l.seen[ch.ID] = ch.Seq
				}
			}
		case "gone":
			delete(l.seen, e.chatID())
		case "msg":
			if e.M == nil {
				continue
			}
			if done, err := l.handle(c, e.chatID(), e.M); done || err != nil {
				return err
			}
		}
	}
}

func (l *listener) catchUp(c *live, id string, ch *cliChat) (done bool, err error) {
	if _, ok := l.seen[id]; !ok {
		l.seen[id] = ch.Read // new to us; for a group we were added to, this is where we joined
	}
	for l.seen[id] < ch.Seq && (l.only == "" || l.only == id) {
		var page struct{ Msgs []*Msg }
		if _, err := l.do("GET", fmt.Sprintf("/api/history?chat=%s&after=%d", id, l.seen[id]), nil, 0, &page); err != nil {
			return false, err
		}
		before := l.seen[id]
		for _, m := range page.Msgs {
			if done, err := l.handle(c, id, m); done || err != nil {
				return done, err
			}
		}
		if l.seen[id] == before { // damaged entries are left out of a page
			l.seen[id] = min(before+pageSize, ch.Seq)
		}
	}
	return false, nil
}

func (l *listener) handle(c *live, id string, m *Msg) (done bool, err error) {
	if m.ID <= l.seen[id] {
		return false, nil
	}
	l.seen[id] = m.ID
	ch := c.chats[id]
	if ch == nil || m.Sys || m.Del || (m.From == c.me && !l.mine) || (l.only != "" && l.only != id) {
		return false, nil
	}
	if err := l.print(c, ch, m); err != nil {
		return false, refused(err.Error()) // nobody is reading our output
	}
	if m.From != c.me {
		if err := c.send(map[string]any{"t": "got", "chat": id, "seq": m.ID}); err != nil && l.left != 1 {
			return false, err
		}
	}
	if l.left > 0 {
		l.left--
	}
	return l.left == 0, nil
}

func (l *listener) print(c *live, ch *cliChat, m *Msg) error {
	at := time.UnixMilli(m.TS)
	if l.json {
		type file struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
			Path string `json:"path"`
		}
		out := struct {
			Chat   string `json:"chat"`
			ChatID string `json:"chatId"`
			DM     bool   `json:"dm"`
			From   string `json:"from"`
			ID     int64  `json:"id"`
			Time   string `json:"time"`
			Text   string `json:"text"`
			File   *file  `json:"file,omitempty"`
		}{c.title(ch), ch.ID, ch.DM, c.user(m.From), m.ID, at.Format(time.RFC3339), m.Text, nil}
		if m.File != nil {
			out.File = &file{m.File.Name, m.File.Size, "/f/" + ch.ID + "/" + m.File.ID + "/" + url.PathEscape(m.File.Name)}
		}
		enc := json.NewEncoder(l.out)
		enc.SetEscapeHTML(false)
		return enc.Encode(out)
	}
	where := ""
	if !ch.DM {
		where = " [" + ch.Name + "]"
	} else if m.From == c.me {
		where = " [to " + c.title(ch) + "]"
	}
	text := m.Text
	if m.File != nil {
		text = strings.TrimSpace(fmt.Sprintf("(file) %s %s", m.File.Name, text))
	}
	_, err := fmt.Fprintf(l.out, "%s%s %s: %s\n", at.Format("15:04"), where, c.user(m.From), printable(text))
	return err
}

// printable keeps a message from controlling the terminal, and indents its
// further lines so that they cannot pass for other messages.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return -1
		}
		return r
	}, s)
	return strings.ReplaceAll(s, "\n", "\n      ")
}
