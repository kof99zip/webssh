package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  32 * 1024,
	WriteBufferSize: 32 * 1024,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

// wsClientMsg is what the browser sends over the terminal socket.
type wsClientMsg struct {
	T     string `json:"t"`     // input | resize | ping | attach | create
	SID   string `json:"sid"`   // session id (attach)
	Host  string `json:"host"`  // host id (create)
	Data  string `json:"data"`  // keystrokes (input)
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
	Name  string `json:"name"`
}

// handleWS upgrades and binds a browser to a persistent session.
//
// Reconnect behaviour — the whole point of this panel:
//   * server side, the SSH session lives independently of the socket
//   * the browser keeps the session id in localStorage and re-attaches with
//     {"t":"attach"} after any drop
//   * on re-attach the 1 MiB ring buffer is replayed, so a laptop that slept
//     for an hour finds the screen exactly where it left off
func (a *App) handleWS(w http.ResponseWriter, r *http.Request) {
	if !a.auth.Authed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade: %v", err)
		return
	}

	conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	})
	// Control frames keep the socket alive through NAT/proxies while the
	// operator sits idle at a shell prompt.
	conn.SetPingHandler(func(msg string) error {
		_ = conn.WriteControl(websocket.PongMessage, []byte(msg), time.Now().Add(5*time.Second))
		return conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	})

	client := &wsClient{conn: conn}
	var cur *Session
	var mu sync.Mutex

	bind := func(s *Session) {
		mu.Lock()
		if cur != nil {
			cur.detach(client)
		}
		cur = s
		mu.Unlock()
		if s != nil {
			client.s = s
			s.attach(client)
		}
	}

	// heartbeat: pings every 25s regardless of terminal activity
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				client.wmu.Lock()
				err := conn.WriteControl(websocket.PingMessage, []byte("hb"), time.Now().Add(5*time.Second))
				client.wmu.Unlock()
				if err != nil {
					return
				}
			}
		}
	}()

	defer func() {
		close(stop)
		mu.Lock()
		if cur != nil {
			cur.detach(client)
		}
		mu.Unlock()
		conn.Close()
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if mt == websocket.PingMessage || mt == websocket.PongMessage {
			continue
		}

		var msg wsClientMsg
		if mt == websocket.BinaryMessage {
			// raw keystroke bytes on the fast path
			mu.Lock()
			s := cur
			mu.Unlock()
			if s != nil {
				s.Write(data)
			}
			continue
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			// treat as raw input for lenient clients
			mu.Lock()
			s := cur
			mu.Unlock()
			if s != nil {
				s.Write(data)
			}
			continue
		}

		switch msg.T {
		case "ping":
			_ = client.send(websocket.TextMessage, []byte(`{"t":"pong"}`))
		case "create":
			s, err := a.hub.Open(msg.Host, msg.Cols, msg.Rows)
			if err != nil {
				b, _ := json.Marshal(map[string]any{"t": "error", "msg": err.Error()})
				_ = client.send(websocket.TextMessage, b)
				continue
			}
			bind(s)
		case "attach":
			if s, ok := a.hub.Get(msg.SID); ok {
				bind(s)
				if msg.Cols > 0 && msg.Rows > 0 {
					s.Resize(msg.Cols, msg.Rows)
				}
			} else {
				b, _ := json.Marshal(map[string]any{"t": "gone", "sid": msg.SID})
				_ = client.send(websocket.TextMessage, b)
			}
		case "input":
			mu.Lock()
			s := cur
			mu.Unlock()
			if s != nil && msg.Data != "" {
				s.Write([]byte(msg.Data))
			}
		case "resize":
			mu.Lock()
			s := cur
			mu.Unlock()
			if s != nil && msg.Cols > 0 && msg.Rows > 0 {
				s.Resize(msg.Cols, msg.Rows)
			}
		case "detach":
			bind(nil)
		case "close":
			mu.Lock()
			s := cur
			mu.Unlock()
			if s != nil {
				s.Close()
				a.hub.mu.Lock()
				delete(a.hub.sessions, s.ID)
				a.hub.mu.Unlock()
			}
		}
	}
}

var _ = strings.TrimSpace
