package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	wsMax    = 64 << 10
	pingEach = 25 * time.Second
)

var ping = textFrame([]byte(`{"t":"ping"}`))

type client struct {
	conn net.Conn
	user string
	sess string

	mu   sync.Mutex
	out  [][]byte // encoded frames, shared between clients
	wake chan struct{}

	saving chan struct{} // one slot per message being written, to limit a flood
}

func newClient(conn net.Conn, user, sess string) *client {
	return &client{conn: conn, user: user, sess: sess, wake: make(chan struct{}, 1), saving: make(chan struct{}, 64)}
}

// A stalled connection is dropped by the write deadline. This only limits what
// can pile up until then; the client resyncs when it reconnects.
const maxQueued = 5000

// send queues a frame and never blocks.
func (c *client) send(b []byte) {
	c.mu.Lock()
	full := len(c.out) >= maxQueued
	if !full {
		c.out = append(c.out, b)
	}
	c.mu.Unlock()
	if full {
		c.conn.Close()
		return
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *client) take() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	q := c.out
	c.out = nil
	return q
}

// flush writes everything queued, joining small frames so that a burst costs
// a few writes instead of one per message.
func (c *client) flush() error {
	q := c.take()
	for len(q) > 0 {
		b := q[0]
		q = q[1:]
		if len(q) > 0 && len(b)+len(q[0]) <= maxJoin {
			b = append(make([]byte, 0, maxJoin), b...)
			for len(q) > 0 && len(b)+len(q[0]) <= maxJoin {
				b = append(b, q[0]...)
				q = q[1:]
			}
		}
		c.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, err := c.conn.Write(b); err != nil {
			return err
		}
	}
	return nil
}

const maxJoin = 4 << 10

func wsUpgrade(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || key == "" ||
		r.Header.Get("Sec-WebSocket-Version") != "13" {
		http.Error(w, "websocket expected", http.StatusBadRequest)
		return nil, nil, errors.New("not a websocket request")
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	_, err = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"))
	return conn, rw, err
}

// textFrame encodes a complete text message. Server frames are the same for
// every client, so a broadcast is encoded once.
func textFrame(p []byte) []byte {
	b := make([]byte, 0, len(p)+10)
	b = append(b, 0x81)
	switch n := len(p); {
	case n < 126:
		b = append(b, byte(n))
	case n < 1<<16:
		b = binary.BigEndian.AppendUint16(append(b, 126), uint16(n))
	default:
		b = binary.BigEndian.AppendUint64(append(b, 127), uint64(n))
	}
	return append(b, p...)
}

// wsRead returns the next complete text message.
func wsRead(conn net.Conn, r *bufio.Reader) ([]byte, error) {
	var msg []byte
	started := false
	for {
		conn.SetReadDeadline(time.Now().Add(3 * pingEach))
		var h [8]byte
		if _, err := io.ReadFull(r, h[:2]); err != nil {
			return nil, err
		}
		fin, op, n := h[0]&0x80 != 0, h[0]&0x0f, uint64(h[1]&0x7f)
		if h[0]&0x70 != 0 || h[1]&0x80 == 0 {
			return nil, errors.New("bad frame")
		}
		if op >= 8 && (n > 125 || !fin) {
			return nil, errors.New("bad control frame")
		}
		switch n {
		case 126:
			if _, err := io.ReadFull(r, h[:2]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(h[:2]))
		case 127:
			if _, err := io.ReadFull(r, h[:8]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(h[:8])
		}
		if n > wsMax || uint64(len(msg))+n > wsMax {
			return nil, errors.New("message too large")
		}
		var mask [4]byte
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return nil, err
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(r, p); err != nil {
			return nil, err
		}
		for i := range p {
			p[i] ^= mask[i&3]
		}
		switch op {
		case 0, 1:
			if (op == 0) != started {
				return nil, errors.New("bad fragmentation")
			}
			started = true
			if msg == nil {
				msg = p
			} else {
				msg = append(msg, p...)
			}
			if fin {
				return msg, nil
			}
		case 8:
			return nil, io.EOF
		case 9:
			// Browsers never ping; other clients can rely on the JSON ping.
		case 10:
		default:
			return nil, errors.New("unsupported frame")
		}
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request, u *User, sess string) {
	conn, rw, err := wsUpgrade(w, r)
	if err != nil {
		if conn != nil {
			conn.Close()
		}
		return
	}
	defer conn.Close()
	c := newClient(conn, u.ID, sess)

	s.mu.Lock()
	if s.st.Sessions[sess] == nil { // logged out while connecting
		s.mu.Unlock()
		return
	}
	s.clients[c] = true
	c.send(textFrame(s.snapshot(u.ID)))
	s.presence()
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		t := time.NewTicker(pingEach)
		defer t.Stop()
		defer conn.Close()
		for {
			select {
			case <-c.wake:
			case <-t.C:
				c.send(ping)
			case <-done:
				return
			}
			if c.flush() != nil {
				return
			}
		}
	}()

	for {
		b, err := wsRead(conn, rw.Reader)
		if err != nil {
			break
		}
		var in inbound
		if json.Unmarshal(b, &in) != nil {
			break
		}
		s.inbound(c, &in)
	}
	close(done)
	s.mu.Lock()
	delete(s.clients, c)
	s.presence()
	s.mu.Unlock()
}
