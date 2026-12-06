package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// ---------------------------------------------------------------------------
// known_hosts (TOFU) store
// ---------------------------------------------------------------------------

type KnownHosts struct {
	mu   sync.RWMutex
	path string
	M    map[string]string `json:"hosts"` // "addr:port" -> "ssh-ed25519 SHA256:xxx"
}

func OpenKnownHosts(path string) (*KnownHosts, error) {
	k := &KnownHosts{path: path, M: map[string]string{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return k, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, k); err != nil {
			return nil, err
		}
	}
	if k.M == nil {
		k.M = map[string]string{}
	}
	return k, nil
}

func (k *KnownHosts) persistLocked() {
	b, _ := json.MarshalIndent(k, "", "  ")
	tmp := k.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, k.path)
	}
}

func (k *KnownHosts) Get(key string) string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.M[key]
}

func (k *KnownHosts) Set(key, fp string) {
	k.mu.Lock()
	k.M[key] = fp
	k.persistLocked()
	k.mu.Unlock()
}

func (k *KnownHosts) Forget(key string) {
	k.mu.Lock()
	delete(k.M, key)
	k.persistLocked()
	k.mu.Unlock()
}

func fingerprintOf(pub ssh.PublicKey) string {
	sum := sha256.Sum256(pub.Marshal())
	return pub.Type() + " " + "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// dialing
// ---------------------------------------------------------------------------

type DialParams struct {
	Addr    string
	Port    int
	User    string
	Auth    string // password | key
	Secret  string
	KeyPEM  string
	Timeout time.Duration
	// AcceptNewHostKey records unknown fingerprints (TOFU). RefuseChanged
	// returns an error when a stored fingerprint differs.
	Known       *KnownHosts
	RefuseChanged bool
}

type DialResult struct {
	Client  *ssh.Client
	HostKey string
	NewHost bool
}

func dialSSH(p DialParams) (*DialResult, error) {
	if p.Timeout == 0 {
		p.Timeout = 20 * time.Second
	}
	addr := net.JoinHostPort(p.Addr, fmt.Sprint(p.Port))
	hkKey := addr

	var hostKeyCallback ssh.HostKeyCallback
	newHost := false
	hostKeyStr := ""

	if p.Known != nil {
		hostKeyCallback = func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			fp := fingerprintOf(key)
			hostKeyStr = fp
			stored := p.Known.Get(hkKey)
			if stored == "" {
				p.Known.Set(hkKey, fp)
				newHost = true
				return nil
			}
			if stored != fp {
				if p.RefuseChanged {
					return fmt.Errorf("主机密钥已变更！\n已记录: %s\n当前:   %s", stored, fp)
				}
				p.Known.Set(hkKey, fp)
				newHost = true
				return nil
			}
			return nil
		}
	} else {
		hostKeyCallback = ssh.InsecureIgnoreHostKey()
	}

	var auths []ssh.AuthMethod
	switch p.Auth {
	case "key":
		signer, err := parseSigner(p.KeyPEM, p.Secret)
		if err != nil {
			return nil, fmt.Errorf("私钥无效: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	case "none":
	default: // password
		if p.Secret != "" {
			auths = append(auths, ssh.Password(p.Secret))
		}
	}
	// keyboard-interactive is what many sshd configs hand out for password auth
	if p.Secret != "" && p.Auth != "key" {
		pw := p.Secret
		auths = append(auths, ssh.KeyboardInteractive(func(name, instruction string, questions []string, echos []bool) ([]string, error) {
			out := make([]string, len(questions))
			for i := range questions {
				out[i] = pw
			}
			return out, nil
		}))
	}

	cfg := &ssh.ClientConfig{
		User:            p.User,
		Auth:            auths,
		HostKeyCallback: hostKeyCallback,
		Timeout:         p.Timeout,
		ClientVersion:   "SSH-2.0-WebSSH_1.0",
	}

	d := net.Dialer{Timeout: p.Timeout, KeepAlive: 15 * time.Second}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}
	_ = conn.SetDeadline(time.Now().Add(p.Timeout))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	client := ssh.NewClient(c, chans, reqs)

	go tcpKeepAliveLoop(client)

	return &DialResult{Client: client, HostKey: hostKeyStr, NewHost: newHost}, nil
}

// tcpKeepAliveLoop keeps the SSH transport warm at the protocol layer.
// keepalive@openssh.com with want-reply both (a) stops sshd's ClientAliveInterval
// from tearing the session down and (b) detects half-open/NAT-expired links.
func tcpKeepAliveLoop(c *ssh.Client) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	miss := 0
	for range t.C {
		ok := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			ok <- err
		}()
		select {
		case err := <-ok:
			if err != nil {
				miss++
			} else {
				miss = 0
			}
		case <-time.After(8 * time.Second):
			miss++
		}
		if miss >= 3 {
			_ = c.Close()
			return
		}
	}
}

func parseSigner(pem string, passphrase string) (ssh.Signer, error) {
	pem = strings.TrimSpace(pem)
	if pem == "" {
		return nil, errors.New("empty key")
	}
	var lastErr error
	for _, enc := range []struct {
		pem  []byte
		pass []byte
	}{{[]byte(pem), nil}, {[]byte(pem), []byte(passphrase)}} {
		s, err := ssh.ParsePrivateKeyWithPassphrase(enc.pem, enc.pass)
		if err == nil {
			return s, nil
		}
		lastErr = err
	}
	// try the other key formats (Putty/RFC4716 handled by x/crypto too)
	if s, err := ssh.ParsePrivateKey([]byte(pem)); err == nil {
		return s, nil
	}
	return nil, lastErr
}

func publicKeyOf(pem string, passphrase string) (string, error) {
	s, err := parseSigner(pem, passphrase)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))), nil
}

// ---------------------------------------------------------------------------
// connection pool for SFTP / exec (separate from terminal sessions)
// ---------------------------------------------------------------------------

type pooled struct {
	client   *ssh.Client
	hostKey  string
	lastUsed time.Time
	mu       sync.Mutex
}

type Pool struct {
	mu       sync.Mutex
	m        map[string]*pooled
	store    *Store
	known    *KnownHosts
	refuse   bool
}

func NewPool(store *Store, known *KnownHosts, refuse bool) *Pool {
	p := &Pool{m: map[string]*pooled{}, store: store, known: known, refuse: refuse}
	go func() {
		for range time.Tick(time.Minute) {
			p.mu.Lock()
			for k, v := range p.m {
				if time.Since(v.lastUsed) > 5*time.Minute {
					v.client.Close()
					delete(p.m, k)
				}
			}
			p.mu.Unlock()
		}
	}()
	return p
}

func (p *Pool) credsFor(hostID string) (*Host, DialParams, error) {
	h, err := p.store.GetHost(hostID)
	if err != nil {
		return nil, DialParams{}, err
	}
	dp := DialParams{
		Addr: h.Addr, Port: h.Port, User: h.User, Auth: h.Auth,
		Secret: h.Secret, Known: p.known, RefuseChanged: p.refuse,
	}
	if h.Auth == "key" && h.KeyID != "" {
		k, err := p.store.GetKey(h.KeyID)
		if err != nil {
			return nil, DialParams{}, fmt.Errorf("私钥不存在: %w", err)
		}
		priv, err := p.store.Open(k.Private)
		if err != nil {
			return nil, DialParams{}, err
		}
		dp.KeyPEM = priv
	}
	// host.Secret may hold a sealed value; decrypt defensively
	if dp.Secret != "" {
		if dec, err := p.store.Open(dp.Secret); err == nil {
			dp.Secret = dec
		}
	}
	return h, dp, nil
}

func (p *Pool) Get(hostID string) (*ssh.Client, error) {
	p.mu.Lock()
	if pc, ok := p.m[hostID]; ok {
		pc.lastUsed = time.Now()
		p.mu.Unlock()
		// liveness probe
		if _, _, err := pc.client.SendRequest("keepalive@openssh.com", true, nil); err == nil {
			return pc.client, nil
		}
		p.mu.Lock()
		delete(p.m, hostID)
		p.mu.Unlock()
		pc.client.Close()
	} else {
		p.mu.Unlock()
	}

	_, dp, err := p.credsFor(hostID)
	if err != nil {
		return nil, err
	}
	res, err := dialSSH(dp)
	if err != nil {
		return nil, err
	}
	pc := &pooled{client: res.Client, hostKey: res.HostKey, lastUsed: time.Now()}
	p.mu.Lock()
	if old, ok := p.m[hostID]; ok {
		old.client.Close()
	}
	p.m[hostID] = pc
	p.mu.Unlock()
	return res.Client, nil
}

func (p *Pool) Drop(hostID string) {
	p.mu.Lock()
	if pc, ok := p.m[hostID]; ok {
		pc.client.Close()
		delete(p.m, hostID)
	}
	p.mu.Unlock()
}

func dataFile(dir, name string) string { return filepath.Join(dir, name) }
