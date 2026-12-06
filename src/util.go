package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// tiny helpers — kept hand-rolled so the binary stays dependency-free
// ---------------------------------------------------------------------------

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func atoi(s string) (int64, error) { return strconv.ParseInt(strings.TrimSpace(s), 10, 64) }

func hmacSHA256(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	return m.Sum(nil)
}

func splitN(s string, sep byte, n int) []string {
	out := make([]string, 0, n)
	for len(out) < n-1 {
		i := strings.IndexByte(s, sep)
		if i < 0 {
			break
		}
		out = append(out, s[:i])
		s = s[i+1:]
	}
	return append(out, s)
}

func hexEncode(b []byte) string { return hex.EncodeToString(b) }

// clientIP understands X-Forwarded-For so the login limiter works behind nginx.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if xr := r.Header.Get("X-Real-IP"); xr != "" {
		return strings.TrimSpace(xr)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------------------------------------------------------------------------
// login throttle: 6 misses / 10 min / IP
// ---------------------------------------------------------------------------

type ipGuard struct {
	m map[string]*ipState
}

type ipState struct {
	fails int
	first time.Time
}

func newIPGuard() *ipGuard { return &ipGuard{m: map[string]*ipState{}} }

const guardWindow = 10 * time.Minute
const guardMax = 6

func (g *ipGuard) blocked(ip string) bool {
	st, ok := g.m[ip]
	if !ok {
		return false
	}
	if time.Since(st.first) > guardWindow {
		delete(g.m, ip)
		return false
	}
	return st.fails >= guardMax
}

func (g *ipGuard) noteFail(ip string) {
	st, ok := g.m[ip]
	if !ok || time.Since(st.first) > guardWindow {
		g.m[ip] = &ipState{fails: 1, first: time.Now()}
		return
	}
	st.fails++
}

func (g *ipGuard) resetFails(ip string) { delete(g.m, ip) }
