package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// On disk:
//
//	state.json        users, sessions, chats, read markers (small, rewritten atomically)
//	chats/<id>.log    newest messages, one JSON object per line, append-only
//	archive/<chat>/   older messages, compressed (see archive.go)
//	reacts/<chat>/<n> reaction changes for messages n*1024 to n*1024+1023, one
//	                  per line: message id, user, emoji
//	files/<chat>/<id> uploads
//
// Only the newest message of each chat is held in memory. History is read
// backwards from the log, using byte offsets as page cursors.
//
// Messages are on disk before anyone sees them (see commit.go). Read markers
// and reactions reach the disk within two seconds.

type User struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Salt []byte `json:"salt"`
	Hash []byte `json:"hash"`
}

type Session struct {
	User string `json:"user"`
	Exp  int64  `json:"exp"`
}

type File struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Size  int64   `json:"size"`
	Voice bool    `json:"voice,omitempty"`
	Dur   float64 `json:"dur,omitempty"`
	W     int     `json:"w,omitempty"`
	H     int     `json:"h,omitempty"`
}

type Msg struct {
	ID   int64  `json:"id"` // 1, 2, 3... within the chat
	From string `json:"from"`
	TS   int64  `json:"ts"`
	Text string `json:"text,omitempty"`
	File *File  `json:"file,omitempty"`
	Sys  bool   `json:"sys,omitempty"`
	Del  bool   `json:"del,omitempty"`
	Cid  string `json:"cid,omitempty"` // client-chosen id, makes resends idempotent
}

type Chat struct {
	ID      string           `json:"id"`
	Name    string           `json:"name,omitempty"`
	DM      bool             `json:"dm,omitempty"`
	Members []string         `json:"members"`
	Read    map[string]int64 `json:"read"` // newest message each member has read
	Got     map[string]int64 `json:"got"`  // ... and has received

	seq    int64
	size   int64     // offset just past the newest message, counted from the first ever
	base   int64     // offset where the log starts; everything before is in segs
	segs   []segment // archived parts, oldest first
	erased int       // counts deletions, so rotate notices them
	last   *Msg
}

func (c *Chat) has(uid string) bool {
	for _, m := range c.Members {
		if m == uid {
			return true
		}
	}
	return false
}

type state struct {
	Users    map[string]*User    `json:"users"`
	Sessions map[string]*Session `json:"sessions"` // keyed by sha256(token)
	Chats    map[string]*Chat    `json:"chats"`
}

type Store struct {
	mu      sync.Mutex // guards everything below, and all appends
	dir     string
	st      state
	dirty   bool            // state has changes not yet saved
	segSize int64           // segmentSize, except in tests
	loose   map[string]bool // reaction files written but not yet synced
	lock    *os.File

	unzip    gzip.Reader // reused by readSegment
	unzipIn  bufio.Reader
	unzipped []byte

	recent []string // user+cid of recent messages, so resends are recognised

	version uint64     // counts snapshots of st, guarded by mu
	saveMu  sync.Mutex // guards writing state.json; taken after mu, never before
	saved   uint64     // newest snapshot on disk, guarded by saveMu
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func isID(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 8
}

func openStore(dir string, segSize int64) (*Store, error) {
	for _, d := range []string{"", "chats", "files", "reacts", "archive"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{dir: dir, segSize: segSize, loose: map[string]bool{}}
	var err error
	if s.lock, err = os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, err
	}
	if lockFile(s.lock) != nil {
		return nil, fmt.Errorf("%s is in use by another chat process", dir)
	}
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		err = json.Unmarshal(b, &s.st)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("state.json: %w", err)
	}
	if s.st.Users == nil {
		s.st.Users = map[string]*User{}
	}
	if s.st.Sessions == nil {
		s.st.Sessions = map[string]*Session{}
	}
	if s.st.Chats == nil {
		s.st.Chats = map[string]*Chat{}
	}
	now := time.Now().Unix()
	for k, v := range s.st.Sessions {
		if v.Exp < now {
			delete(s.st.Sessions, k)
		}
	}
	for _, c := range s.st.Chats {
		if c.Read == nil {
			c.Read = map[string]int64{}
		}
		if c.Got == nil {
			c.Got = map[string]int64{}
		}
		err := s.recover(c)
		if err == nil {
			err = s.splitReactions(c)
		}
		if err == nil {
			err = s.rotate(c)
		}
		if err != nil {
			return nil, fmt.Errorf("chat %s: %w", c.ID, err)
		}
	}
	tmp, _ := filepath.Glob(filepath.Join(dir, "files", "*", "*.tmp"))
	for _, f := range tmp {
		os.Remove(f)
	}
	return s, nil
}

func (s *Store) logPath(id string) string { return filepath.Join(s.dir, "chats", id+".log") }

// recover drops a half-written final line (power loss) and loads the last message.
func (s *Store) recover(c *Chat) error {
	f, err := os.OpenFile(s.logPath(c.ID), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	size := fi.Size()
	c.size = 0
	buf := make([]byte, 4096)
	for end := size; end > 0; {
		n := min(end, int64(len(buf)))
		if _, err := f.ReadAt(buf[:n], end-n); err != nil {
			return err
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			c.size = end - n + int64(i) + 1
			break
		}
		end -= n
	}
	if c.size != size {
		if err := f.Truncate(c.size); err != nil {
			return err
		}
	}
	var firstID int64
	if c.size > 0 {
		n, err := f.ReadAt(buf[:32], 0)
		if err != nil && err != io.EOF {
			return err
		}
		if firstID, err = lineID(buf[:n]); err != nil {
			return err
		}
	}
	if err := s.loadSegments(c, firstID); err != nil {
		return err
	}
	c.size += c.base
	lines, _, err := s.page(c, c.size, 10)
	if err != nil || len(lines) == 0 {
		return err
	}
	for _, l := range lines {
		var m Msg
		if json.Unmarshal(l, &m) == nil && m.Cid != "" {
			s.recent = append(s.recent, m.From+m.Cid)
		}
	}
	newest := lines[len(lines)-1]
	c.last = &Msg{}
	if json.Unmarshal(newest, c.last) != nil {
		// Power failed while this line was being erased. The id comes first, so it survives.
		c.last = &Msg{Del: true}
		if c.last.ID, err = lineID(newest); err != nil {
			return err
		}
	}
	c.seq = c.last.ID
	return nil
}

// page returns up to n messages ending at offset end, oldest first, and the
// offset to pass as end for the page before (0 = beginning reached). It reads
// on into the archive as needed. Caller holds mu.
func (s *Store) page(c *Chat, end int64, n int) ([][]byte, int64, error) {
	var out [][]byte
	for n > 0 && end > 0 {
		var lines [][]byte
		var start int64
		if end > c.base {
			f, err := os.Open(s.logPath(c.ID))
			if err != nil {
				return nil, 0, err
			}
			lines, start, err = tail(f, end-c.base, n)
			f.Close()
			if err != nil {
				return nil, 0, err
			}
			start += c.base
		} else {
			i := slices.IndexFunc(c.segs, func(g segment) bool { return end <= g.end })
			b, err := s.readSegment(c, c.segs[i])
			if err != nil {
				return nil, 0, err
			}
			lines, start, err = tail(bytes.NewReader(b), end-c.segs[i].start, n)
			if err != nil {
				return nil, 0, err
			}
			start += c.segs[i].start
		}
		out = append(lines, out...)
		n -= len(lines)
		end = start
	}
	return out, end, nil
}

// tail returns up to n lines before offset end, and the offset of the first.
func tail(f io.ReaderAt, end int64, n int) ([][]byte, int64, error) {
	const chunk = 16 << 10
	var buf []byte
	start := end
	for start > 0 && bytes.Count(buf, []byte{'\n'}) <= n {
		k := min(start, chunk)
		start -= k
		nb := make([]byte, int(k)+len(buf))
		if _, err := f.ReadAt(nb[:k], start); err != nil {
			return nil, 0, err
		}
		copy(nb[k:], buf)
		buf = nb
	}
	if start > 0 { // drop the partial first line
		i := bytes.IndexByte(buf, '\n') + 1
		buf = buf[i:]
		start += int64(i)
	}
	lines := bytes.Split(bytes.TrimSuffix(buf, []byte{'\n'}), []byte{'\n'})
	for len(lines) > n {
		start += int64(len(lines[0])) + 1
		lines = lines[1:]
	}
	return lines, start, nil
}

// syncDir makes a created or renamed file's directory entry durable. Not every
// system can do this, and none needs it to work, so errors are ignored.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

func lineID(line []byte) (id int64, err error) {
	_, err = fmt.Sscanf(string(line[:min(len(line), 32)]), `{"id":%d`, &id)
	return
}

// place is where a message's line is: a byte range in the log, or in archive
// segment seg if that is not -1.
type place struct {
	seg        int
	start, end int64
}

// find locates a message by binary search: ids only ever increase. Caller holds mu.
func (s *Store) find(c *Chat, id int64) (*Msg, place, error) {
	at := place{seg: -1}
	var r io.ReaderAt
	size := c.size - c.base
	if n := len(c.segs); n > 0 && id <= c.segs[n-1].last {
		at.seg = sort.Search(n, func(i int) bool { return id <= c.segs[i].last })
		b, err := s.readSegment(c, c.segs[at.seg])
		if err != nil {
			return nil, at, err
		}
		r, size = bytes.NewReader(b), int64(len(b))
	} else {
		f, err := os.Open(s.logPath(c.ID))
		if err != nil {
			return nil, at, err
		}
		defer f.Close()
		r = f
	}
	buf := make([]byte, 4096)
	for lo, hi := int64(0), size; lo < hi; {
		mid := (lo + hi) / 2
		for at.start = mid; at.start > lo; {
			n := min(at.start-lo, int64(len(buf)))
			if _, err := r.ReadAt(buf[:n], at.start-n); err != nil {
				return nil, at, err
			}
			if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
				at.start += int64(i) + 1 - n
				break
			}
			at.start -= n
		}
		for at.end = mid; at.end < hi; {
			n := min(hi-at.end, int64(len(buf)))
			if _, err := r.ReadAt(buf[:n], at.end); err != nil {
				return nil, at, err
			}
			if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
				at.end += int64(i) + 1
				break
			}
			at.end += n
		}
		line := make([]byte, at.end-at.start)
		if _, err := r.ReadAt(line, at.start); err != nil {
			return nil, at, err
		}
		got, err := lineID(line)
		if err != nil {
			return nil, at, err
		}
		switch {
		case got < id:
			lo = at.end
		case got > id:
			hi = at.start
		default:
			m := &Msg{}
			return m, at, json.Unmarshal(line, m)
		}
	}
	return nil, at, errNoMsg
}

// erase overwrites a message with a shorter, space-padded marker, so its
// content is gone from disk and no other offset moves. Caller holds mu.
func (s *Store) erase(c *Chat, m *Msg, at place) error {
	gone := &Msg{ID: m.ID, From: m.From, TS: m.TS, Del: true}
	b, err := json.Marshal(gone)
	if err != nil {
		return err
	}
	pad := int(at.end-at.start) - 1 - len(b)
	if pad < 0 {
		return errors.New("message line too short to erase")
	}
	b = append(b, bytes.Repeat([]byte{' '}, pad)...)
	c.erased++
	if at.seg < 0 {
		err = overwrite(s.logPath(c.ID), b, at.start)
	} else {
		g := c.segs[at.seg]
		var data []byte
		if data, err = s.readSegment(c, g); err != nil {
			return err
		}
		copy(data[at.start:], b)
		p := filepath.Join(s.archiveDir(c.ID), g.name())
		if err = writeSegment(p+".tmp", data); err == nil {
			err = os.Rename(p+".tmp", p)
		}
		syncDir(filepath.Dir(p))
	}
	if err != nil {
		return err
	}
	if c.last != nil && c.last.ID == m.ID {
		c.last = gone
	}
	if m.File != nil && isID(m.File.ID) {
		return os.Remove(filepath.Join(s.dir, "files", c.ID, m.File.ID))
	}
	return nil
}

func overwrite(path string, b []byte, at int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.WriteAt(b, at); err != nil {
		return err
	}
	return f.Sync()
}

const reactSpan = 1024 // messages per reaction file, so a page reads one or two small files

func (s *Store) reactDir(chat string) string { return filepath.Join(s.dir, "reacts", chat) }

func reactLine(id int64, uid, emoji string) string {
	// The leading newline keeps an earlier half-written line from spoiling this one.
	return fmt.Sprintf("\n%d %s %s\n", id, uid, emoji)
}

// setReaction records a user's one reaction to a message; "" removes it.
// Caller holds mu.
func (s *Store) setReaction(c *Chat, id int64, uid, emoji string) error {
	p := filepath.Join(s.reactDir(c.ID), strconv.FormatInt(id/reactSpan, 10))
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(s.reactDir(c.ID), 0o700); err == nil {
			f, err = os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		}
	}
	if err != nil {
		return err
	}
	defer f.Close()
	s.loose[p] = true
	_, err = f.WriteString(reactLine(id, uid, emoji))
	return err
}

// eachReaction calls f for every intact line of a reaction file, oldest first.
func eachReaction(path string, f func(id int64, uid, emoji string)) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	for line := range strings.Lines(string(b)) {
		num, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		uid, emoji, ok := strings.Cut(rest, " ")
		if id, err := strconv.ParseInt(num, 10, 64); err == nil && ok && isID(uid) {
			f(id, uid, emoji)
		}
	}
	return err
}

// reactions returns message id -> user -> emoji for messages from..to.
// Caller holds mu.
func (s *Store) reactions(c *Chat, from, to int64) (map[int64]map[string]string, error) {
	out := map[int64]map[string]string{}
	for n := from / reactSpan; n <= to/reactSpan; n++ {
		err := eachReaction(filepath.Join(s.reactDir(c.ID), strconv.FormatInt(n, 10)), func(id int64, uid, emoji string) {
			switch {
			case id < from || id > to:
			case emoji == "":
				delete(out[id], uid)
			default:
				if out[id] == nil {
					out[id] = map[string]string{}
				}
				out[id][uid] = emoji
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// splitReactions converts the older layout, one chats/<id>.react per chat. The
// old file goes last, so an interrupted conversion simply starts over.
func (s *Store) splitReactions(c *Chat) error {
	old := filepath.Join(s.dir, "chats", c.ID+".react")
	if _, err := os.Stat(old); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	dir := s.reactDir(c.ID)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		parts := map[int64]*strings.Builder{}
		err := eachReaction(old, func(id int64, uid, emoji string) {
			p := parts[id/reactSpan]
			if p == nil {
				p = &strings.Builder{}
				parts[id/reactSpan] = p
			}
			p.WriteString(reactLine(id, uid, emoji))
		})
		if err != nil {
			return err
		}
		tmp := dir + ".tmp"
		if err := os.RemoveAll(tmp); err != nil {
			return err
		}
		if err := os.Mkdir(tmp, 0o700); err != nil {
			return err
		}
		for n, p := range parts {
			if err := writeSync(filepath.Join(tmp, strconv.FormatInt(n, 10)), strings.NewReader(p.String())); err != nil {
				return err
			}
		}
		syncDir(tmp)
		if err := os.Rename(tmp, dir); err != nil {
			return err
		}
		syncDir(filepath.Dir(dir))
	}
	return os.Remove(old)
}

func writeSync(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// encodeState encodes the state for writeState. Caller holds mu.
func (s *Store) encodeState() ([]byte, uint64, error) {
	b, err := json.Marshal(&s.st)
	s.version++
	return b, s.version, err
}

// writeState replaces state.json atomically, unless a newer version is there.
func (s *Store) writeState(b []byte, version uint64) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if version <= s.saved {
		return nil
	}
	p := filepath.Join(s.dir, "state.json")
	if err := writeSync(p+".tmp", bytes.NewReader(b)); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	syncDir(s.dir)
	s.saved = version
	return nil
}

// save writes the state before returning. Caller holds mu.
func (s *Store) save() error {
	b, v, err := s.encodeState()
	if err == nil {
		err = s.writeState(b, v)
	}
	if err == nil {
		s.dirty = false
	}
	return err
}

// flush saves what changed since the last call, without holding mu while the
// disk works.
func (s *Store) flush() error {
	s.mu.Lock()
	var b []byte
	var v uint64
	var err error
	if s.dirty {
		b, v, err = s.encodeState()
		s.dirty = false
	}
	var loose map[string]bool
	if len(s.loose) > 0 {
		loose, s.loose = s.loose, map[string]bool{}
	}
	s.mu.Unlock()
	for p := range loose {
		f, e := os.OpenFile(p, os.O_WRONLY, 0)
		if errors.Is(e, os.ErrNotExist) {
			continue // the chat was deleted
		}
		if e == nil {
			e = f.Sync()
			f.Close()
			syncDir(filepath.Dir(p))
		}
		err = errors.Join(err, e)
	}
	if b != nil {
		if e := s.writeState(b, v); e != nil {
			s.mu.Lock()
			s.dirty = true
			s.mu.Unlock()
			err = errors.Join(err, e)
		}
	}
	return err
}

func (s *Store) dropChat(id string) {
	delete(s.st.Chats, id)
	os.Remove(s.logPath(id))
	os.RemoveAll(s.reactDir(id))
	os.RemoveAll(s.archiveDir(id))
	os.RemoveAll(filepath.Join(s.dir, "files", id))
}

func (s *Store) userByName(name string) *User {
	for _, u := range s.st.Users {
		if strings.EqualFold(u.Name, name) {
			return u
		}
	}
	return nil
}

// Hashing is deliberately slow; one at a time keeps a login flood off the CPU.
var hashMu sync.Mutex

func hashPassword(pw string, salt []byte) []byte {
	hashMu.Lock()
	defer hashMu.Unlock()
	k, err := pbkdf2.Key(sha256.New, pw, salt, 600_000, 32)
	if err != nil {
		panic(err)
	}
	return k
}

func newPassword(pw string) (salt, hash []byte) {
	salt = make([]byte, 16)
	rand.Read(salt)
	return salt, hashPassword(pw, salt)
}

func checkPassword(pw string, salt, hash []byte) bool {
	return subtle.ConstantTimeCompare(hashPassword(pw, salt), hash) == 1
}

func (s *Store) filesDir(chat string) string { return filepath.Join(s.dir, "files", chat) }

func (s *Store) filePath(chat, id string) string { return filepath.Join(s.dir, "files", chat, id) }

func (s *Store) saveUpload(chat, id string, r io.Reader) (int64, error) {
	dir := filepath.Join(s.dir, "files", chat)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	p := filepath.Join(dir, id)
	f, err := os.OpenFile(p+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, r)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(p+".tmp", p)
	}
	if err != nil {
		os.Remove(p + ".tmp")
	} else {
		syncDir(dir)
	}
	return n, err
}
