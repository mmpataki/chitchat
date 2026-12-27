package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxHits = 50

type hit struct {
	Chat string `json:"chat"`
	M    *Msg   `json:"m"`
}

// One search at a time keeps memory use flat however many people are typing.
var searchMu sync.Mutex

// search finds messages containing every word of q, newest first, in one chat
// or in all of the user's.
func (s *Server) search(w http.ResponseWriter, r *http.Request, u *User, _ string) {
	q := r.URL.Query()
	words := strings.Fields(strings.ToLower(q.Get("q")))
	if len(words) == 0 || len(q.Get("q")) > 200 {
		reply(w, nil, bad("Type something to find"))
		return
	}
	s.mu.Lock()
	var chats []*Chat
	for _, c := range s.st.Chats {
		if c.has(u.ID) && (q.Get("chat") == "" || q.Get("chat") == c.ID) {
			chats = append(chats, c)
		}
	}
	s.mu.Unlock()

	searchMu.Lock()
	defer searchMu.Unlock()
	hits, more := []hit{}, false
	for _, c := range chats {
		found, err := s.searchChat(r.Context(), c, words, maxHits+1)
		if err != nil {
			if r.Context().Err() == nil {
				reply(w, nil, err)
			}
			return
		}
		hits = append(hits, found...)
		slices.SortStableFunc(hits, func(a, b hit) int { return int(b.M.TS - a.M.TS) })
		if len(hits) > maxHits {
			hits, more = hits[:maxHits], true
		}
	}
	reply(w, map[string]any{"hits": hits, "more": more}, nil)
}

// searchChat reads a chat backwards one file at a time. The lock is held only
// while a file is read, so a long search does not hold up the chat.
func (s *Store) searchChat(ctx context.Context, c *Chat, words []string, limit int) (hits []hit, err error) {
	// The longest word is looked for in the raw line first, as decoding every
	// message is slow. That needs a word JSON does not write differently.
	probe := []byte(slices.MaxFunc(words, func(a, b string) int { return len(a) - len(b) }))
	if bytes.ContainsAny(probe, "\"\\<>&\u2028\u2029") {
		probe = nil
	}
	var buf, low []byte
	s.mu.Lock()
	end := c.size
	s.mu.Unlock()
	for end > 0 && len(hits) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err // the person typed on
		}
		buf, end, err = s.chunk(c, end, buf)
		if err != nil {
			return nil, err
		}
		for rest := bytes.TrimSuffix(buf, []byte{'\n'}); len(rest) > 0 && len(hits) < limit; {
			i := bytes.LastIndexByte(rest, '\n')
			line := rest[i+1:]
			rest = rest[:max(i, 0)]
			if probe != nil {
				if low = appendLower(low[:0], line); !bytes.Contains(low, probe) {
					continue
				}
			}
			var m Msg
			if json.Unmarshal(line, &m) == nil && matches(&m, words) {
				hits = append(hits, hit{c.ID, &m})
			}
		}
	}
	return hits, nil
}

func matches(m *Msg, words []string) bool {
	if m.Sys || m.Del {
		return false
	}
	text := m.Text
	if m.File != nil && !m.File.Voice {
		text = m.File.Name
	}
	text = strings.ToLower(text)
	for _, w := range words {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

// appendLower is bytes.ToLower into a reused buffer.
func appendLower(dst, b []byte) []byte {
	for i := 0; i < len(b); {
		c := b[i]
		if c < utf8.RuneSelf {
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			dst = append(dst, c)
			i++
			continue
		}
		r, n := utf8.DecodeRune(b[i:])
		dst = utf8.AppendRune(dst, unicode.ToLower(r))
		i += n
	}
	return dst
}

// chunk returns the lines before offset end that share a file with it, using
// buf if it is large enough, and the offset where they start.
func (s *Store) chunk(c *Chat, end int64, buf []byte) ([]byte, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.Chats[c.ID] != c {
		return nil, 0, errNoChat
	}
	if end <= c.base {
		i := slices.IndexFunc(c.segs, func(g segment) bool { return end <= g.end })
		b, err := s.readSegment(c, c.segs[i])
		if err != nil {
			return nil, 0, err
		}
		return append(buf[:0], b[:end-c.segs[i].start]...), c.segs[i].start, nil
	}
	f, err := os.Open(s.logPath(c.ID))
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	buf = slices.Grow(buf[:0], int(end-c.base))[:end-c.base]
	_, err = f.ReadAt(buf, 0)
	return buf, c.base, err
}

// ---- attachments past their time ----

// expireFiles deletes uploads older than keep. Their messages stay, and show
// that the file is gone.
func (s *Store) expireFiles(keep time.Duration) (removed int, err error) {
	root := s.filesDir("")
	chats, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-keep)
	for _, chat := range chats {
		if !isID(chat.Name()) {
			continue
		}
		files, err := os.ReadDir(s.filesDir(chat.Name()))
		if err != nil {
			return removed, err
		}
		for _, f := range files {
			fi, err := f.Info()
			if err != nil || !isID(f.Name()) || !fi.Mode().IsRegular() || !fi.ModTime().Before(cutoff) {
				continue
			}
			if err := os.Remove(s.filePath(chat.Name(), f.Name())); err != nil {
				return removed, err
			}
			removed++
		}
	}
	return removed, nil
}

// goneFiles returns which of these messages have lost their attachment.
func (s *Store) goneFiles(chat string, lines []json.RawMessage) []int64 {
	gone := []int64{}
	for _, l := range lines {
		if !bytes.Contains(l, []byte(`"file":{`)) {
			continue
		}
		var m Msg
		if json.Unmarshal(l, &m) != nil || m.File == nil || !isID(m.File.ID) {
			continue
		}
		if _, err := os.Stat(s.filePath(chat, m.File.ID)); os.IsNotExist(err) {
			gone = append(gone, m.ID)
		}
	}
	return gone
}
