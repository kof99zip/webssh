package main

import (
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
)

// ---------------------------------------------------------------------------
// Scrollback ring buffer
// ---------------------------------------------------------------------------

type ring struct {
	mu   sync.Mutex
	buf  []byte
	size int
}

func newRing(size int) *ring {
	return &ring{buf: make([]byte, 0, size), size: size}
}

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.size {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.size:]...)
	}
	return n, nil
}

func (r *ring) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]byte, len(r.buf))
	copy(out, r.buf)
	return out
}

// ---------------------------------------------------------------------------
// Terminal session — survives browser disconnects
// ---------------------------------------------------------------------------

type Session struct {
	ID       string
	HostID   string
	HostName string

	client *ssh.Client
	sess   *ssh.Session
	stdin  *sessionWriter
	buf    *ring

	mu        sync.Mutex
	clients   map[*wsClient]struct{}
	closed    bool
	lastSeen  time.Time
	cols      int
	rows      int
	createdAt time.Time
	bytes     int64

	hub *Hub
}

type sessionWriter struct {
	w   interface{ Write([]byte) (int, error) }
	mu  sync.Mutex
	cls bool
}

func (s *sessionWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cls {
		return 0, errors.New("session closed")
	}
	return s.w.Write(p)
}

type wsClient struct {
	conn *websocket.Conn
	wmu  sync.Mutex
	s    *Session
}

func (c *wsClient) send(t int, data []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.conn.WriteMessage(t, data)
}

// ---------------------------------------------------------------------------
// Hub
// ---------------------------------------------------------------------------

type Hub struct {
	mu       sync.Mutex
	sessions map[string]*Session
	store    *Store
	known    *KnownHosts
	refuse   bool
	detach   time.Duration
}

func NewHub(store *Store) *Hub {
	h := &Hub{sessions: map[string]*Session{}, store: store, detach: 2 * time.Hour}
	go h.reaper()
	return h
}

func (h *Hub) reaper() {
	for range time.Tick(30 * time.Second) {
		now := time.Now()
		h.mu.Lock()
		for id, s := range h.sessions {
			s.mu.Lock()
			attached := len(s.clients) > 0
			last := s.lastSeen
			s.mu.Unlock()
			if attached {
				continue
			}
			if now.Sub(last) > h.detach {
				log.Printf("reaping detached session %s (idle %s)", id, now.Sub(last).Round(time.Second))
				s.Close()
				delete(h.sessions, id)
			}
		}
		h.mu.Unlock()
	}
}

func (h *Hub) Get(id string) (*Session, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[id]
	return s, ok
}

func (h *Hub) List() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]map[string]any, 0, len(h.sessions))
	for _, s := range h.sessions {
		s.mu.Lock()
		out = append(out, map[string]any{
			"id": s.ID, "hostID": s.HostID, "host": s.HostName,
			"clients": len(s.clients), "createdAt": s.createdAt.Unix(),
			"lastSeen": s.lastSeen.Unix(), "bytes": s.bytes,
			"cols": s.cols, "rows": s.rows,
		})
		s.mu.Unlock()
	}
	return out
}

func (h *Hub) CloseAll() {
	h.mu.Lock()
	list := make([]*Session, 0, len(h.sessions))
	for _, s := range h.sessions {
		list = append(list, s)
	}
	h.mu.Unlock()
	for _, s := range list {
		s.Close()
	}
}

func (h *Hub) CloseByHostID(hostID string) {
	h.mu.Lock()
	var list []*Session
	for _, s := range h.sessions {
		if s.HostID == hostID {
			list = append(list, s)
		}
	}
	h.mu.Unlock()
	for _, s := range list {
		s.Close()
		h.mu.Lock()
		delete(h.sessions, s.ID)
		h.mu.Unlock()
	}
}

// Open creates a new terminal session for a host.
func (h *Hub) Open(hostID string, cols, rows int) (*Session, error) {
	host, dp, err := (&Pool{store: h.store, known: h.known, refuse: h.refuse}).credsFor(hostID)
	if err != nil {
		return nil, err
	}
	dp.Known = h.known
	dp.RefuseChanged = h.refuse
	dp.Timeout = 25 * time.Second

	res, err := dialSSH(dp)
	if err != nil {
		return nil, err
	}
	c := res.Client

	sess, err := c.NewSession()
	if err != nil {
		c.Close()
		return nil, err
	}
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 32
	}
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		sess.Close()
		c.Close()
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		c.Close()
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		c.Close()
		return nil, err
	}
	erPipe, _ := sess.StderrPipe()

	if err := sess.Shell(); err != nil {
		sess.Close()
		c.Close()
		return nil, err
	}

	s := &Session{
		ID:        randID(),
		HostID:    hostID,
		HostName:  host.Name,
		client:    c,
		sess:      sess,
		stdin:     &sessionWriter{w: stdin},
		buf:       newRing(1 << 20),
		clients:   map[*wsClient]struct{}{},
		lastSeen:  time.Now(),
		cols:      cols,
		rows:      rows,
		createdAt: time.Now(),
		hub:       h,
	}

	h.store.TouchHost(hostID)
	if res.HostKey != "" && host.Fingerprint != res.HostKey {
		h.store.SetFingerprint(hostID, res.HostKey)
	}

	h.mu.Lock()
	h.sessions[s.ID] = s
	h.mu.Unlock()

	// pump remote output into the ring buffer and to whoever is attached
	pump := func(r interface{ Read([]byte) (int, error) }) {
		b := make([]byte, 32*1024)
		for {
			n, err := r.Read(b)
			if n > 0 {
				chunk := b[:n]
				s.buf.Write(chunk)
				s.mu.Lock()
				s.bytes += int64(n)
				s.lastSeen = time.Now()
				targets := make([]*wsClient, 0, len(s.clients))
				for c := range s.clients {
					targets = append(targets, c)
				}
				s.mu.Unlock()
				for _, cl := range targets {
					if e := cl.send(websocket.BinaryMessage, chunk); e != nil {
						s.detach(cl)
					}
				}
			}
			if err != nil {
				break
			}
		}
	}
	go pump(stdout)
	go pump(erPipe)

	go func() {
		err := sess.Wait()
		msg := "\r\n\x1b[33m[会话已结束]\x1b[0m\r\n"
		if err != nil {
			msg = "\r\n\x1b[31m[会话结束: " + err.Error() + "]\x1b[0m\r\n"
		}
		_, _ = s.buf.Write([]byte(msg))
		s.mu.Lock()
		targets := make([]*wsClient, 0, len(s.clients))
		for c := range s.clients {
			targets = append(targets, c)
		}
		s.mu.Unlock()
		for _, cl := range targets {
			_ = cl.send(websocket.BinaryMessage, []byte(msg))
			_ = cl.send(websocket.TextMessage, []byte(`{"t":"exit"}`))
			cl.conn.Close()
		}
		s.Close()
		h.mu.Lock()
		delete(h.sessions, s.ID)
		h.mu.Unlock()
	}()

	return s, nil
}

func (s *Session) Write(p []byte) {
	if _, err := s.stdin.Write(p); err != nil {
		s.Close()
	}
}

func (s *Session) Resize(cols, rows int) {
	s.mu.Lock()
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	_ = s.sess.WindowChange(rows, cols)
}

func (s *Session) attach(c *wsClient) {
	s.mu.Lock()
	s.clients[c] = struct{}{}
	s.lastSeen = time.Now()
	s.mu.Unlock()
	// replay scrollback so the operator sees what happened while away
	if b := s.buf.Snapshot(); len(b) > 0 {
		_ = c.send(websocket.BinaryMessage, b)
	}
	hello, _ := json.Marshal(map[string]any{
		"t": "attached", "id": s.ID, "host": s.HostName,
		"cols": s.cols, "rows": s.rows,
	})
	_ = c.send(websocket.TextMessage, hello)
}

func (s *Session) detach(c *wsClient) {
	s.mu.Lock()
	delete(s.clients, c)
	s.lastSeen = time.Now()
	s.mu.Unlock()
}

func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.stdin.mu.Lock()
	s.stdin.cls = true
	s.stdin.mu.Unlock()
	_ = s.sess.Close()
	_ = s.client.Close()
}

func (s *Session) Attached() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}
