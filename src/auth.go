package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// ---------------------------------------------------------------------------
// master key + at-rest encryption
// ---------------------------------------------------------------------------

const masterKeyLen = 32

func loadMasterKey(path string) (*[masterKeyLen]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil && len(b) >= masterKeyLen {
		var k [masterKeyLen]byte
		copy(k[:], b[:masterKeyLen])
		return &k, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var k [masterKeyLen]byte
	if _, err := rand.Read(k[:]); err != nil {
		return nil, err
	}
	// 0600: this file decrypts every stored credential
	if err := os.WriteFile(path, k[:], 0o600); err != nil {
		return nil, err
	}
	log.Printf("已生成主密钥 %s —— 请备份，丢失后所有已存密码/私钥无法解密", path)
	return &k, nil
}

// ---------------------------------------------------------------------------
// auth
// ---------------------------------------------------------------------------

type authFile struct {
	Username string `json:"username"`
	Hash     string `json:"hash"`
	Secret   string `json:"secret"` // HMAC secret for session cookies
}

func OpenAuth(path string, _ *[masterKeyLen]byte) (*Auth, error) {
	au := &Auth{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		h, _ := bcrypt.GenerateFromPassword([]byte("admin"), 12)
		au.a = authFile{Username: "admin", Hash: string(h), Secret: hex.EncodeToString(secret)}
		if err := au.save(); err != nil {
			return nil, err
		}
		log.Printf("首次启动：默认账号 admin / admin —— 登录后请立刻改密码")
		return au, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &au.a); err != nil {
		return nil, err
	}
	if au.a.Secret == "" {
		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		au.a.Secret = hex.EncodeToString(secret)
		_ = au.save()
	}
	return au, nil
}

func (au *Auth) save() error {
	b, _ := json.MarshalIndent(au.a, "", "  ")
	tmp := au.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, au.path)
}

const cookieName = "webssh_sess"

func (au *Auth) sign(v string) string {
	mac := hmacSHA256([]byte(au.a.Secret), []byte(v))
	return v + "." + hex.EncodeToString(mac)
}

func (au *Auth) verify(tok string) bool {
	i := len(tok) - 65
	if i <= 0 || tok[i] != '.' {
		return false
	}
	v, sig := tok[:i], tok[i+1:]
	want := hex.EncodeToString(hmacSHA256([]byte(au.a.Secret), []byte(v)))
	return subtle.ConstantTimeCompare([]byte(sig), []byte(want)) == 1
}

func (au *Auth) Login(w http.ResponseWriter, username, password string) error {
	au.mu.RLock()
	u, h := au.a.Username, au.a.Hash
	au.mu.RUnlock()
	if subtle.ConstantTimeCompare([]byte(username), []byte(u)) != 1 {
		// burn comparable time on the user check
		_ = bcrypt.CompareHashAndPassword([]byte(h), []byte(password))
		return errors.New("用户名或密码错误")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(h), []byte(password)); err != nil {
		return errors.New("用户名或密码错误")
	}
	exp := time.Now().Add(30 * 24 * time.Hour).Unix()
	payload := hex.EncodeToString([]byte(username)) + "|" + itoa(exp)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: au.sign(payload), Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 30 * 24 * 3600,
	})
	return nil
}

func (au *Auth) Logout(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
}

func (au *Auth) Authed(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil || !au.verify(c.Value) {
		return false
	}
	v := c.Value[:len(c.Value)-65]
	parts := splitN(v, '|', 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := atoi(parts[1])
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	return true
}

func (au *Auth) Username() string {
	au.mu.RLock()
	defer au.mu.RUnlock()
	return au.a.Username
}

func (au *Auth) ChangePassword(old, next string) error {
	au.mu.Lock()
	defer au.mu.Unlock()
	if err := bcrypt.CompareHashAndPassword([]byte(au.a.Hash), []byte(old)); err != nil {
		return errors.New("原密码错误")
	}
	if len(next) < 6 {
		return errors.New("新密码至少 6 位")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(next), 12)
	if err != nil {
		return err
	}
	au.a.Hash = string(h)
	// rotate the cookie secret so other sessions die
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	au.a.Secret = hex.EncodeToString(secret)
	return au.save()
}

// ---------------------------------------------------------------------------
// api.go-facing wrappers — session cookie helpers + login throttle
// ---------------------------------------------------------------------------

type Auth struct {
	path  string
	mu    sync.RWMutex
	a     authFile
	gmu   sync.Mutex
	guard *ipGuard
}

func (au *Auth) User() string { return au.Username() }

// setCookie mints a fresh 30-day cookie for the current user.
func (au *Auth) setCookie(w http.ResponseWriter) {
	au.mu.RLock()
	u, secret := au.a.Username, au.a.Secret
	au.mu.RUnlock()
	exp := time.Now().Add(30 * 24 * time.Hour).Unix()
	payload := hex.EncodeToString([]byte(u)) + "|" + itoa(exp)
	mac := hex.EncodeToString(hmacSHA256([]byte(secret), []byte(payload)))
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: payload + "." + mac, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 30 * 24 * 3600,
	})
}

func (au *Auth) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
}

func (au *Auth) guardInit() {
	au.gmu.Lock()
	if au.guard == nil {
		au.guard = newIPGuard()
	}
	au.gmu.Unlock()
}

func (au *Auth) blocked(ip string) bool {
	au.guardInit()
	au.gmu.Lock()
	defer au.gmu.Unlock()
	return au.guard.blocked(ip)
}

func (au *Auth) noteFail(ip string) {
	au.guardInit()
	au.gmu.Lock()
	au.guard.noteFail(ip)
	au.gmu.Unlock()
}

func (au *Auth) resetFails(ip string) {
	au.guardInit()
	au.gmu.Lock()
	au.guard.resetFails(ip)
	au.gmu.Unlock()
}

// CheckPassword validates without changing anything.
func (au *Auth) CheckPassword(pw string) bool {
	au.mu.RLock()
	h := au.a.Hash
	au.mu.RUnlock()
	return bcrypt.CompareHashAndPassword([]byte(h), []byte(pw)) == nil
}

// validUsername: 1-32 chars from [A-Za-z0-9_.-], must start with a letter/digit.
func validUsername(u string) error {
	if len(u) < 2 || len(u) > 32 {
		return errors.New("用户名长度 2-32 位")
	}
	for i, c := range u {
		ok := c == '_' || c == '.' || c == '-' ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !ok {
			return errors.New("用户名只能包含字母、数字、下划线、点、横线")
		}
		if i == 0 && (c == '_' || c == '.' || c == '-') {
			return errors.New("用户名必须以字母或数字开头")
		}
	}
	return nil
}

// SetAccount renames the account and (optionally) changes the password, then
// rotates the cookie secret so other sessions die. pw == "" keeps the old hash.
// Caller re-issues its own cookie afterwards.
func (au *Auth) SetAccount(user, pw string) error {
	au.mu.Lock()
	defer au.mu.Unlock()

	if user != au.a.Username {
		if err := validUsername(user); err != nil {
			return err
		}
		au.a.Username = user
	}
	if pw != "" {
		if len(pw) < 6 {
			return errors.New("新密码至少 6 位")
		}
		h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
		if err != nil {
			return err
		}
		au.a.Hash = string(h)
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	au.a.Secret = hex.EncodeToString(secret)
	return au.save()
}

// SetPassword replaces the hash and rotates the cookie secret, killing other
// sessions. The caller re-issues its own cookie afterwards.
func (au *Auth) SetPassword(pw string) error {
	if len(pw) < 6 {
		return errors.New("新密码至少 6 位")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return err
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	au.mu.Lock()
	au.a.Hash = string(h)
	au.a.Secret = hex.EncodeToString(secret)
	err = au.save()
	au.mu.Unlock()
	return err
}
