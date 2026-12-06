package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// persistent inventory
// ---------------------------------------------------------------------------

type Host struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Group       string `json:"group"`
	Addr        string `json:"addr"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	Auth        string `json:"auth"` // password | key
	Secret      string `json:"secret,omitempty"`
	KeyID       string `json:"keyID,omitempty"`
	Note        string `json:"note"`
	Color       string `json:"color"`
	LastUsed    int64  `json:"lastUsed"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

func (h *Host) AddrPort() string {
	p := h.Port
	if p == 0 {
		p = 22
	}
	return h.Addr + ":" + itoa(int64(p))
}

type SSHKey struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Private string `json:"private"` // sealed
	Public  string `json:"public"`
	Comment string `json:"comment"`
	Created int64  `json:"created"`
}

type Store struct {
	mu     sync.RWMutex
	path   string
	aead   cipher.AEAD
	Hosts  []Host   `json:"hosts"`
	Keys   []SSHKey `json:"keys"`
	Groups []string `json:"groups"`
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func OpenStore(path string, key *[masterKeyLen]byte) (*Store, error) {
	aead, err := newAEAD(key[:])
	if err != nil {
		return nil, err
	}
	s := &Store{path: path, aead: aead, Groups: []string{"默认"}}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, s)
}

func (s *Store) persist() error {
	b, err := json.MarshalIndent(struct {
		Hosts  []Host   `json:"hosts"`
		Keys   []SSHKey `json:"keys"`
		Groups []string `json:"groups"`
	}{s.Hosts, s.Keys, s.Groups}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Seal encrypts a secret for at-rest storage. Returns "" on empty input so
// callers can keep the previous value when a form field is left blank.
func (s *Store) Seal(plain string) string {
	if plain == "" {
		return ""
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	out := s.aead.Seal(nonce, nonce, []byte(plain), nil)
	return "enc:v1:" + base64.StdEncoding.EncodeToString(out)
}

func (s *Store) Open(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	// pre-v1.1 stores kept plaintext; accept those so upgrades don't break
	if len(sealed) < 7 || sealed[:7] != "enc:v1:" {
		return sealed, nil
	}
	raw, err := base64.StdEncoding.DecodeString(sealed[7:])
	if err != nil {
		return "", err
	}
	ns := s.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("密文损坏")
	}
	plain, err := s.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", errors.New("解密失败，master.key 可能已更换")
	}
	return string(plain), nil
}

func randID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- hosts ----

func (s *Store) ListHosts() []Host {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Host, len(s.Hosts))
	copy(out, s.Hosts)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Group != out[j].Group {
			return out[i].Group < out[j].Group
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (s *Store) GetHost(id string) (*Host, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.Hosts {
		if s.Hosts[i].ID == id {
			h := s.Hosts[i]
			return &h, nil
		}
	}
	return nil, errors.New("主机不存在")
}

func (s *Store) SaveHost(h Host) (Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	h.Name = trim(h.Name)
	h.Addr = trim(h.Addr)
	if h.Name == "" {
		return h, errors.New("名称不能为空")
	}
	if h.Addr == "" {
		return h, errors.New("地址不能为空")
	}
	h.Addr = stringsTrimPrefix(h.Addr, "ssh://")
	// allow "host:2222" pasted into the address box
	if i := lastColon(h.Addr); i > 0 && h.Addr[0] != '[' {
		if p, err := atoi(h.Addr[i+1:]); err == nil && p > 0 && p < 65536 && (h.Port == 0 || h.Port == 22) {
			h.Port = int(p)
			h.Addr = h.Addr[:i]
		}
	}
	if h.Port == 0 {
		h.Port = 22
	}
	if h.User == "" {
		h.User = "root"
	}
	if h.Group == "" {
		h.Group = "默认"
	}
	if h.Auth == "" {
		h.Auth = "password"
	}

	found := false
	for i := range s.Hosts {
		if s.Hosts[i].ID == h.ID && h.ID != "" {
			// blank secret means "keep what's stored"
			if h.Secret == "" {
				h.Secret = s.Hosts[i].Secret
			}
			if h.Fingerprint == "" {
				h.Fingerprint = s.Hosts[i].Fingerprint
			}
			s.Hosts[i] = h
			found = true
			break
		}
	}
	if !found {
		if h.ID == "" {
			h.ID = randID()
		}
		s.Hosts = append(s.Hosts, h)
	}
	if !s.hasGroupLocked(h.Group) {
		s.Groups = append(s.Groups, h.Group)
	}
	return h, s.persist()
}

func (s *Store) hasGroupLocked(g string) bool {
	for _, x := range s.Groups {
		if x == g {
			return true
		}
	}
	return false
}

func (s *Store) DeleteHost(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Hosts {
		if s.Hosts[i].ID == id {
			s.Hosts = append(s.Hosts[:i], s.Hosts[i+1:]...)
			return s.persist()
		}
	}
	return nil
}

func (s *Store) TouchHost(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Hosts {
		if s.Hosts[i].ID == id {
			s.Hosts[i].LastUsed = time.Now().Unix()
			_ = s.persist()
			return
		}
	}
}

func (s *Store) SetFingerprint(id, fp string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Hosts {
		if s.Hosts[i].ID == id {
			s.Hosts[i].Fingerprint = fp
			_ = s.persist()
			return
		}
	}
}

func (s *Store) GroupsSnapshot() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := append([]string{}, s.Groups...)
	sort.Strings(out)
	return out
}

// AddGroup registers a new empty group. Rejects duplicates and empty names.
func (s *Store) AddGroup(name string) error {
	name = trim(name)
	if name == "" {
		return errors.New("分组名不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasGroupLocked(name) {
		return errors.New("分组已存在")
	}
	s.Groups = append(s.Groups, name)
	return s.persist()
}

// RenameGroup renames a group and moves every host in it. If the target name
// already exists the two groups merge (hosts fold into the target).
func (s *Store) RenameGroup(from, to string) error {
	from, to = trim(from), trim(to)
	if from == "" || to == "" {
		return errors.New("分组名不能为空")
	}
	if from == to {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, x := range s.Groups {
		if x == from {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("分组不存在")
	}
	s.Groups = append(s.Groups[:idx], s.Groups[idx+1:]...)
	for i := range s.Hosts {
		if s.Hosts[i].Group == from {
			s.Hosts[i].Group = to
		}
	}
	if !s.hasGroupLocked(to) {
		s.Groups = append(s.Groups, to)
	}
	return s.persist()
}

// DeleteGroup removes a group; its hosts fall back to "默认".
func (s *Store) DeleteGroup(name string) error {
	name = trim(name)
	if name == "" {
		return errors.New("分组名不能为空")
	}
	if name == "默认" {
		return errors.New("默认分组不能删除")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, x := range s.Groups {
		if x == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("分组不存在")
	}
	s.Groups = append(s.Groups[:idx], s.Groups[idx+1:]...)
	for i := range s.Hosts {
		if s.Hosts[i].Group == name {
			s.Hosts[i].Group = "默认"
		}
	}
	if !s.hasGroupLocked("默认") {
		s.Groups = append(s.Groups, "默认")
	}
	return s.persist()
}

// ---- keys ----

func (s *Store) ListKeys() []SSHKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SSHKey, len(s.Keys))
	copy(out, s.Keys)
	return out
}

func (s *Store) GetKey(id string) (*SSHKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.Keys {
		if s.Keys[i].ID == id {
			k := s.Keys[i]
			return &k, nil
		}
	}
	return nil, errors.New("私钥不存在")
}

func (s *Store) SaveKey(k SSHKey) (SSHKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k.Name = trim(k.Name)
	if k.Name == "" {
		return k, errors.New("私钥名称不能为空")
	}
	for i := range s.Keys {
		if s.Keys[i].ID == k.ID && k.ID != "" {
			// rename only: keep the material
			if k.Private == "" {
				k.Private = s.Keys[i].Private
			}
			if k.Public == "" {
				k.Public = s.Keys[i].Public
			}
			if k.Comment == "" {
				k.Comment = s.Keys[i].Comment
			}
			k.Created = s.Keys[i].Created
			s.Keys[i] = k
			return k, s.persist()
		}
	}
	if k.ID == "" {
		k.ID = randID()
	}
	if k.Created == 0 {
		k.Created = time.Now().Unix()
	}
	s.Keys = append(s.Keys, k)
	return k, s.persist()
}

func (s *Store) DeleteKey(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Keys {
		if s.Keys[i].ID == id {
			s.Keys = append(s.Keys[:i], s.Keys[i+1:]...)
			for j := range s.Hosts {
				if s.Hosts[j].KeyID == id {
					s.Hosts[j].KeyID = ""
					s.Hosts[j].Auth = "password"
				}
			}
			return s.persist()
		}
	}
	return nil
}

// small helpers kept local so the file has no odd imports
func trim(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

func stringsTrimPrefix(s, p string) string {
	if len(s) >= len(p) && s[:len(p)] == p {
		return s[len(p):]
	}
	return s
}

func lastColon(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' {
			return i
		}
	}
	return -1
}
