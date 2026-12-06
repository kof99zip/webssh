package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

type apiErr struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, apiErr{Error: msg})
}

// wrap gates every data endpoint behind the session cookie.
func (a *App) wrap(fn func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.auth.Authed(r) {
			fail(w, http.StatusUnauthorized, "未登录")
			return
		}
		fn(w, r)
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	return dec.Decode(v)
}

// ---------------------------------------------------------------------------
// auth endpoints
// ---------------------------------------------------------------------------

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method")
		return
	}
	ip := clientIP(r)
	if a.auth.blocked(ip) {
		fail(w, http.StatusTooManyRequests, "尝试过于频繁，请 10 分钟后再试")
		return
	}
	var body struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.User != a.auth.User() || !a.auth.CheckPassword(body.Password) {
		a.auth.noteFail(ip)
		fail(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	a.auth.resetFails(ip)
	a.auth.setCookie(w)
	writeJSON(w, 200, map[string]any{"ok": true, "user": a.auth.User()})
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	a.auth.clearCookie(w)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	if !a.auth.Authed(r) {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	writeJSON(w, 200, map[string]any{"user": a.auth.User()})
}

// handleAccount changes the panel username and/or password. Either field may be
// omitted: an empty "new" keeps the current password, an unchanged "user" keeps
// the current name. The current password is always required.
func (a *App) handleAccount(w http.ResponseWriter, r *http.Request) {
	if !a.auth.Authed(r) {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	var body struct {
		Old  string `json:"old"`
		User string `json:"user"`
		New  string `json:"new"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	if body.User == "" {
		body.User = a.auth.User()
	}
	if !a.auth.CheckPassword(body.Old) {
		fail(w, 403, "原密码错误")
		return
	}
	if body.User == a.auth.User() && body.New == "" {
		fail(w, 400, "没有任何修改")
		return
	}
	if err := a.auth.SetAccount(body.User, body.New); err != nil {
		fail(w, 400, err.Error())
		return
	}
	a.auth.setCookie(w) // rotate the signature, re-sign ourselves
	writeJSON(w, 200, map[string]any{"ok": true, "user": a.auth.User()})
}

// handlePassword kept for older front-ends: password only.
func (a *App) handlePassword(w http.ResponseWriter, r *http.Request) {
	if !a.auth.Authed(r) {
		fail(w, http.StatusUnauthorized, "未登录")
		return
	}
	var body struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	if !a.auth.CheckPassword(body.Old) {
		fail(w, 403, "原密码错误")
		return
	}
	if err := a.auth.SetPassword(body.New); err != nil {
		fail(w, 400, err.Error())
		return
	}
	a.auth.setCookie(w) // rotate the signature
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// inventory
// ---------------------------------------------------------------------------

func (a *App) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	hosts := a.store.ListHosts()
	keys := a.store.ListKeys()
	pubKeys := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		pubKeys = append(pubKeys, map[string]any{
			"id": k.ID, "name": k.Name, "public": k.Public,
			"comment": k.Comment, "created": k.Created,
		})
	}
	writeJSON(w, 200, map[string]any{
		"hosts":    hosts,
		"keys":     pubKeys,
		"groups":   a.store.GroupsSnapshot(),
		"sessions": a.hub.List(),
		"user":     a.auth.User(),
		"version":  version,
	})
}

func (a *App) handleHosts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.store.ListHosts())
}

func (a *App) handleHostSave(w http.ResponseWriter, r *http.Request) {
	var h Host
	if err := decode(r, &h); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	// Accept a plaintext password / key passphrase from the UI and seal it here.
	if h.Secret != "" && !looksSealed(h.Secret) {
		h.Secret = a.store.Seal(h.Secret)
	}
	saved, err := a.store.SaveHost(h)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	saved.Secret = ""
	writeJSON(w, 200, saved)
}

// ---------------------------------------------------------------------------
// groups
// ---------------------------------------------------------------------------

func (a *App) handleGroupAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	if err := a.store.AddGroup(body.Name); err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "groups": a.store.GroupsSnapshot()})
}

func (a *App) handleGroupRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	if err := a.store.RenameGroup(body.From, body.To); err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "groups": a.store.GroupsSnapshot()})
}

func (a *App) handleGroupDelete(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if err := a.store.DeleteGroup(name); err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "groups": a.store.GroupsSnapshot()})
}

func (a *App) handleHostDelete(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		fail(w, 400, "缺少 id")
		return
	}
	a.hub.CloseByHostID(id)
	a.pool.Drop(id)
	if err := a.store.DeleteHost(id); err != nil {
		fail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type testReq struct {
	HostID string `json:"hostID"`
	Name   string `json:"name"`
	Addr   string `json:"addr"`
	Port   int    `json:"port"`
	User   string `json:"user"`
	Auth   string `json:"auth"`
	Secret string `json:"secret"`
	KeyID  string `json:"keyID"`
	Banner string `json:"banner"`
}

func (a *App) handleHostTest(w http.ResponseWriter, r *http.Request) {
	var req testReq
	if err := decode(r, &req); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	dp := DialParams{Addr: req.Addr, Port: req.Port, User: req.User, Auth: req.Auth, Timeout: 15 * time.Second}
	if dp.Port == 0 {
		dp.Port = 22
	}
	// Resolve credential material: prefer explicit input, else fall back to the stored host.
	if req.Secret != "" {
		dp.Secret = req.Secret
	} else if req.HostID != "" {
		if h, err := a.store.GetHost(req.HostID); err == nil && h.Secret != "" {
			if dec, e := a.store.Open(h.Secret); e == nil {
				dp.Secret = dec
			}
		}
	}
	keyID := req.KeyID
	if keyID == "" && req.HostID != "" {
		if h, err := a.store.GetHost(req.HostID); err == nil {
			keyID = h.KeyID
		}
	}
	if req.Auth == "key" {
		if keyID != "" {
			if k, err := a.store.GetKey(keyID); err == nil {
				if priv, e := a.store.Open(k.Private); e == nil {
					dp.KeyPEM = priv
				}
			}
		}
	}
	dp.Known = a.known
	start := time.Now()
	res, err := dialSSH(dp)
	if err != nil {
		fail(w, 200, "连接失败: "+err.Error())
		return
	}
	defer res.Client.Close()
	lat := time.Since(start).Milliseconds()
	writeJSON(w, 200, map[string]any{
		"ok": true, "latency": lat, "hostKey": res.HostKey,
	})
}

func (a *App) handleKeys(w http.ResponseWriter, r *http.Request) {
	keys := a.store.ListKeys()
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{
			"id": k.ID, "name": k.Name, "public": k.Public,
			"comment": k.Comment, "created": k.Created,
		})
	}
	writeJSON(w, 200, out)
}

func (a *App) handleKeySave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Private string `json:"private"`
		Comment string `json:"comment"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	k := SSHKey{ID: body.ID, Name: body.Name, Comment: body.Comment}
	if strings.TrimSpace(body.Private) != "" {
		pub, err := publicKeyOf(body.Private, "")
		if err != nil {
			fail(w, 400, "私钥解析失败: "+err.Error())
			return
		}
		k.Public = pub
		k.Private = a.store.Seal(strings.TrimSpace(body.Private) + "\n")
	}
	saved, err := a.store.SaveKey(k)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": saved.ID, "name": saved.Name, "public": saved.Public})
}

func (a *App) handleKeyGenerate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		Type string `json:"type"`
		Bits int    `json:"bits"`
	}
	_ = decode(r, &body)
	if body.Name == "" {
		body.Name = "webssh-" + randID()[:6]
	}
	priv, pub, err := generateKey(body.Type, body.Bits, body.Name)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	k := SSHKey{Name: body.Name, Private: a.store.Seal(priv), Public: strings.TrimSpace(pub), Comment: body.Name}
	saved, err := a.store.SaveKey(k)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": saved.ID, "name": saved.Name, "public": saved.Public, "private": priv})
}

func (a *App) handleKeyPublic(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	k, err := a.store.GetKey(id)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, k.Public)
}

func (a *App) handleKeyDelete(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		fail(w, 400, "缺少 id")
		return
	}
	if err := a.store.DeleteKey(id); err != nil {
		fail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// sessions
// ---------------------------------------------------------------------------

func (a *App) handleSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.hub.List())
}

func (a *App) handleSessionClose(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	_ = decode(r, &body)
	if s, ok := a.hub.Get(body.ID); ok {
		s.Close()
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func looksSealed(s string) bool {
	if len(s) < 32 {
		return false
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// remote file manager (SFTP)
// ---------------------------------------------------------------------------

type fileEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	Mode    string `json:"mode"`
	ModTime int64  `json:"modTime"`
	Link    bool   `json:"link"`
}

func sftpFor(client *ssh.Client) (*sftpClient, error) {
	return newSFTP(client)
}

func (a *App) handleFileList(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("host")
	dir := r.URL.Query().Get("path")
	if dir == "" {
		dir = "."
	}
	client, err := a.pool.Get(hostID)
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()

	abs, err := sc.RealPath(dir)
	if err != nil {
		abs = dir
	}
	infos, err := sc.ReadDir(abs)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	entries := make([]fileEntry, 0, len(infos)+1)
	for _, fi := range infos {
		p := joinRemote(abs, fi.Name())
		entries = append(entries, fileEntry{
			Name: fi.Name(), Path: p, IsDir: fi.IsDir(),
			Size: fi.Size(), Mode: fi.Mode().String(),
			ModTime: fi.ModTime().Unix(), Link: fi.Mode()&os.ModeSymlink != 0,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	writeJSON(w, 200, map[string]any{
		"path": abs, "entries": entries,
		"home": sc.Home(),
	})
}

func (a *App) handleMkdir(w http.ResponseWriter, r *http.Request) {
	var body fileBody
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	client, err := a.pool.Get(body.Host)
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()
	abs, _ := sc.RealPath(body.Path)
	if err := sc.MkdirAll(abs); err != nil {
		fail(w, 400, err.Error())
		return
	}
	resp := map[string]any{"ok": true, "path": abs}
	if body.Mode != "" {
		m, err := parseMode(body.Mode)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		if err := sc.Chmod(abs, m); err != nil {
			fail(w, 400, err.Error())
			return
		}
		resp["mode"] = fmt.Sprintf("%04o", uint32(m))
	}
	writeJSON(w, 200, resp)
}

func (a *App) handleRename(w http.ResponseWriter, r *http.Request) {
	a.fileOp(w, r, func(sc *sftpClient, body fileBody) error {
		if body.To == "" {
			return errors.New("缺少目标路径")
		}
		return sc.Rename(body.Path, body.To)
	})
}

func (a *App) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	a.fileOp(w, r, func(sc *sftpClient, body fileBody) error {
		return sc.RemoveAll(body.Path)
	})
}

// handleChmod applies an octal mode to one path. With recursive:true it walks
// the whole subtree (dirs + files), skipping symlinks so nothing outside the
// tree is ever touched. The reply carries how many nodes changed.
func (a *App) handleChmod(w http.ResponseWriter, r *http.Request) {
	var body fileBody
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	mode, err := parseMode(body.Mode)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	client, err := a.pool.Get(body.Host)
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()

	abs, err := sc.RealPathL(body.Path)
	if err != nil {
		abs = body.Path
	}
	fi, err := sc.Lstat(abs)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		fail(w, 400, "这是一个符号链接，chmod 会改到它指向的目标，已拒绝")
		return
	}
	if !body.Recursive || !fi.IsDir() {
		if err := sc.Chmod(abs, mode); err != nil {
			fail(w, 400, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "changed": 1, "mode": fmt.Sprintf("%04o", uint32(mode))})
		return
	}
	n, skipped, err := sc.ChmodTree(abs, mode, true)
	if err != nil {
		fail(w, 400, fmt.Sprintf("已修改 %d 项后失败: %v", n, err))
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "changed": n, "mode": fmt.Sprintf("%04o", uint32(mode)),
		"skipped": skipped,
	})
}

// parseMode accepts "644", "0644", "4755" and rejects anything that is not a
// pure octal literal or that exceeds the 07777 range.
func parseMode(s string) (os.FileMode, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("缺少权限值")
	}
	if len(s) > 4 {
		return 0, errors.New("权限格式错误，最多 4 位八进制，例如 644 / 755 / 4755")
	}
	v, err := strconv.ParseUint(s, 8, 16)
	if err != nil || v > 0o7777 {
		return 0, errors.New("权限格式错误，最多 4 位八进制，例如 644 / 755 / 4755")
	}
	return os.FileMode(v), nil
}

type fileBody struct {
	Host      string `json:"host"`
	Path      string `json:"path"`
	To        string `json:"to"`
	Mode      string `json:"mode"`
	Content   string `json:"content"`
	Recursive bool   `json:"recursive"`
	Mkdir     bool   `json:"mkdir"`
}

func (a *App) fileOp(w http.ResponseWriter, r *http.Request, fn func(*sftpClient, fileBody) error) {
	var body fileBody
	if err := decode(r, &body); err != nil {
		fail(w, 400, "请求格式错误")
		return
	}
	client, err := a.pool.Get(body.Host)
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()
	if err := fn(sc, body); err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) handleFileRead(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("host")
	path := r.URL.Query().Get("path")
	client, err := a.pool.Get(hostID)
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()
	const maxEdit = 2 << 20
	fi, err := sc.Stat(path)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	if fi.Size() > maxEdit {
		fail(w, 400, fmt.Sprintf("文件过大 (%s)，超过 2MB 无法在线编辑", humanSize(fi.Size())))
		return
	}
	data, err := sc.ReadFile(path)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"path": path, "content": string(data), "size": len(data),
		"mode": fi.Mode().String(), "modTime": fi.ModTime().Unix(),
	})
}

func (a *App) handleFileWrite(w http.ResponseWriter, r *http.Request) {
	a.fileOp(w, r, func(sc *sftpClient, body fileBody) error {
		return sc.WriteFile(body.Path, []byte(body.Content))
	})
}

func (a *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("host")
	path := r.URL.Query().Get("path")
	client, err := a.pool.Get(hostID)
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()
	f, err := sc.Open(path)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	defer f.Close()
	fi, _ := f.Stat()
	name := filepath.Base(path)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	if fi != nil {
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	}
	_, _ = io.Copy(w, f)
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	hostID := q.Get("host")
	dir := q.Get("path")
	// rel maps a part index onto a relative path (folder uploads send
	// webkitRelativePath here); without it every file lands flat in dir.
	var rel []string
	if raw := q.Get("rel"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &rel); err != nil {
			fail(w, 400, "rel 参数格式错误")
			return
		}
	}
	var mode os.FileMode
	if m := q.Get("mode"); m != "" {
		parsed, err := parseMode(m)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		mode = parsed
	}
	if err := r.ParseMultipartForm(256 << 20); err != nil {
		fail(w, 400, "上传解析失败: "+err.Error())
		return
	}
	client, err := a.pool.Get(hostID)
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()

	absDir, err := sc.RealPath(dir)
	if err != nil {
		fail(w, 400, "目标目录无效: "+err.Error())
		return
	}
	if fi, err := sc.Stat(absDir); err != nil {
		fail(w, 400, "目标目录不存在: "+err.Error())
		return
	} else if !fi.IsDir() {
		fail(w, 400, "目标路径不是目录: "+absDir)
		return
	}

	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		files = r.MultipartForm.File["file"]
	}
	if len(files) == 0 {
		fail(w, 400, "没有收到文件")
		return
	}
	written := make([]string, 0, len(files))
	for i, fh := range files {
		name := filepath.Base(fh.Filename)
		if name == "." || name == "/" || name == "" {
			fail(w, 400, fmt.Sprintf("非法文件名: %q", fh.Filename))
			return
		}
		sub := ""
		if i < len(rel) {
			sub = cleanRel(rel[i])
		}
		destDir := absDir
		// rel entries are the browser's webkitRelativePath, i.e. the file's
		// path *including* its own name ("deep/n.txt") — only the dir part
		// belongs in the destination, otherwise we create a directory named
		// after the file and drop the payload a level too deep.
		if sub != "" {
			if dirPart := path.Dir(sub); dirPart != "." && dirPart != "/" {
				destDir = joinRemote(absDir, dirPart)
				if err := sc.MkdirAll(destDir); err != nil {
					fail(w, 500, fmt.Sprintf("%s: 建目录失败 %v", dirPart, err))
					return
				}
			}
		}
		dst := joinRemote(destDir, name)
		src, err := fh.Open()
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		n, werr := sc.WriteFromAtomic(dst, src)
		src.Close()
		if werr != nil {
			fail(w, 500, fmt.Sprintf("%s: %v", name, werr))
			return
		}
		if mode != 0 {
			if err := sc.Chmod(dst, mode); err != nil {
				written = append(written, fmt.Sprintf("%s (%s, chmod 失败: %v)", name, humanSize(n), err))
				continue
			}
		}
		label := name
		if sub != "" {
			if path.Base(sub) == name {
				label = sub
			} else {
				label = sub + "/" + name
			}
		}
		written = append(written, fmt.Sprintf("%s (%s)", label, humanSize(n)))
	}
	writeJSON(w, 200, map[string]any{"ok": true, "written": written, "dir": absDir})
}

// handleFileStat returns one entry's metadata — the permission dialog uses it to
// prefill the octal box and to lock the recursive toggle for plain files.
func (a *App) handleFileStat(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	client, err := a.pool.Get(q.Get("host"))
	if err != nil {
		fail(w, 502, "SSH 连接失败: "+err.Error())
		return
	}
	sc, err := sftpFor(client)
	if err != nil {
		fail(w, 502, "SFTP 不可用: "+err.Error())
		return
	}
	defer sc.Close()
	abs, err := sc.RealPathL(q.Get("path"))
	if err != nil {
		abs = q.Get("path")
	}
	fi, err := sc.Lstat(abs)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"path": abs, "name": fi.Name(), "isDir": fi.IsDir(),
		"size": fi.Size(), "mode": fmt.Sprintf("%04o", uint32(fi.Mode().Perm())),
		"modeStr": fi.Mode().String(), "modTime": fi.ModTime().Unix(),
		"link": fi.Mode()&os.ModeSymlink != 0,
	})
}

// cleanRel neutralises a browser-supplied relative path: no absolute roots, no
// .. segments, no backslashes — only a plain nested path survives.
func cleanRel(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "/")
	parts := []string{}
	for _, seg := range strings.Split(p, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "/")
}

func joinRemote(dir, name string) string {
	if dir == "" {
		return name
	}
	if strings.HasSuffix(dir, "/") {
		return dir + name
	}
	return dir + "/" + name
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

var _ = sync.Once{}
