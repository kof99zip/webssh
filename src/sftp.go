package main

import (
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// sftpClient wraps pkg/sftp with a resolved home directory and small helpers.
type sftpClient struct {
	c    *sftp.Client
	home string
}

func newSFTP(client *ssh.Client) (*sftpClient, error) {
	c, err := sftp.NewClient(client, sftp.MaxPacket(1<<15))
	if err != nil {
		return nil, err
	}
	sc := &sftpClient{c: c}
	if wd, err := c.Getwd(); err == nil {
		sc.home = wd
	} else {
		sc.home = "/"
	}
	return sc, nil
}

func (s *sftpClient) Close() error { return s.c.Close() }

func (s *sftpClient) Home() string { return s.home }

func (s *sftpClient) RealPath(p string) (string, error) {
	if p == "" || p == "." || p == "~" {
		return s.home, nil
	}
	if strings.HasPrefix(p, "~/") {
		p = path.Join(s.home, p[2:])
	}
	if !strings.HasPrefix(p, "/") {
		p = path.Join(s.home, p)
	}
	if rp, err := s.c.RealPath(p); err == nil {
		return rp, nil
	}
	return path.Clean(p), nil
}

// RealPathL resolves p to an absolute path without following a final symlink.
// chmod/stat/delete must see the link itself: resolving it first would make
// the symlink guard fire too late and rewrite whatever the link points at.
func (s *sftpClient) RealPathL(p string) (string, error) {
	if p == "" || p == "." || p == "~" {
		return s.home, nil
	}
	if strings.HasPrefix(p, "~/") {
		p = path.Join(s.home, p[2:])
	}
	if !strings.HasPrefix(p, "/") {
		p = path.Join(s.home, p)
	}
	p = path.Clean(p)
	dir, base := path.Dir(p), path.Base(p)
	if base == "/" || base == "." {
		return p, nil
	}
	// only the parent chain is resolved, the last component stays as typed
	if rd, err := s.c.RealPath(dir); err == nil {
		return path.Join(rd, base), nil
	}
	return p, nil
}

func (s *sftpClient) ReadDir(p string) ([]os.FileInfo, error) {
	fis, err := s.c.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := make([]os.FileInfo, 0, len(fis))
	for _, fi := range fis {
		out = append(out, fi)
	}
	return out, nil
}

func (s *sftpClient) Stat(p string) (os.FileInfo, error) { return s.c.Stat(p) }

// Lstat does not follow a trailing symlink — used before chmod so a link to
// /etc/shadow never gets its target rewritten.
func (s *sftpClient) Lstat(p string) (os.FileInfo, error) { return s.c.Lstat(p) }

// OpenMode opens with explicit flags (sftp v3 supports O_WRONLY|O_CREATE|...).
func (s *sftpClient) OpenMode(p string, flags int) (*sftp.File, error) {
	return s.c.OpenFile(p, flags)
}

func (s *sftpClient) Open(p string) (*sftp.File, error) { return s.c.Open(p) }

func (s *sftpClient) ReadFile(p string) ([]byte, error) {
	f, err := s.c.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func (s *sftpClient) WriteFile(p string, data []byte) error {
	// write to a temp file then rename so a dropped connection cannot truncate
	// the original in place
	tmp := p + ".webssh.tmp"
	f, err := s.c.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = s.c.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = s.c.Remove(tmp)
		return err
	}
	if fi, err := s.c.Stat(p); err == nil {
		_ = s.c.Chmod(tmp, fi.Mode().Perm())
	}
	// plain SSH_FXP_RENAME refuses to clobber an existing target (OpenSSH
	// replies SSH_FX_FAILURE), so try the posix extension and fall back
	if err := s.c.PosixRename(tmp, p); err != nil {
		_ = s.c.Remove(p)
		if err2 := s.c.Rename(tmp, p); err2 != nil {
			_ = s.c.Remove(tmp)
			return err2
		}
	}
	return nil
}

func (s *sftpClient) WriteFrom(dst string, r io.Reader) (int64, error) {
	f, err := s.c.Create(dst)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// WriteFromAtomic streams into a sibling temp file and renames over the target,
// so an interrupted upload never leaves a half-written file behind.
func (s *sftpClient) WriteFromAtomic(dst string, r io.Reader) (int64, error) {
	tmp := dst + ".webssh.tmp"
	n, err := s.WriteFrom(tmp, r)
	if err != nil {
		_ = s.c.Remove(tmp)
		return n, err
	}
	if err := s.c.PosixRename(tmp, dst); err != nil {
		// plain rename refuses to clobber; drop the old name first, then retry
		_ = s.c.Remove(dst)
		if e2 := s.c.Rename(tmp, dst); e2 != nil {
			_ = s.c.Remove(tmp)
			return n, e2
		}
	}
	return n, nil
}

// ChmodTree applies mode to p and, when recursive, to every descendant.
// Symlinks are skipped: chmod over SFTP resolves them server-side, so touching
// a link would rewrite the permissions of whatever it points at.
func (s *sftpClient) ChmodTree(p string, mode os.FileMode, recursive bool) (int, []string, error) {
	done, skipped, err := s.chmodTree(p, mode, recursive, 0)
	return done, skipped, err
}

func (s *sftpClient) chmodTree(p string, mode os.FileMode, recursive bool, depth int) (int, []string, error) {
	if depth > 64 {
		return 0, nil, fmt.Errorf("目录层级过深，已停止于 %s", p)
	}
	fi, err := s.c.Lstat(p)
	if err != nil {
		return 0, nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return 0, []string{p}, nil
	}
	if err := s.c.Chmod(p, mode); err != nil {
		return 0, nil, fmt.Errorf("%s: %w", p, err)
	}
	n := 1
	var skipped []string
	if recursive && fi.IsDir() {
		fis, err := s.c.ReadDir(p)
		if err != nil {
			return n, nil, fmt.Errorf("%s: %w", p, err)
		}
		for _, child := range fis {
			cp := path.Join(p, child.Name())
			cn, cs, cerr := s.chmodTree(cp, mode, true, depth+1)
			n += cn
			skipped = append(skipped, cs...)
			if cerr != nil {
				return n, skipped, cerr
			}
		}
	}
	return n, skipped, nil
}

// MkdirParents creates every missing parent of the given file path.
func (s *sftpClient) MkdirParents(filePath string) error {
	return s.MkdirAll(path.Dir(filePath))
}

func (s *sftpClient) MkdirAll(p string) error {
	if p == "" || p == "/" {
		return nil
	}
	cur := "/"
	parts := strings.Split(strings.TrimPrefix(path.Clean(p), "/"), "/")
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur = path.Join(cur, part)
		if _, err := s.c.Stat(cur); err == nil {
			continue
		}
		if err := s.c.Mkdir(cur); err != nil {
			return fmt.Errorf("创建 %s 失败: %w", cur, err)
		}
	}
	return nil
}

func (s *sftpClient) Rename(from, to string) error { return s.c.Rename(from, to) }

func (s *sftpClient) Chmod(p string, mode os.FileMode) error { return s.c.Chmod(p, mode) }

func (s *sftpClient) RemoveAll(p string) error {
	// Lstat, not Stat: a symlink to a directory must be unlinked as a link,
	// never walked into — that would delete the target's contents.
	fi, err := s.c.Lstat(p)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return s.c.Remove(p)
	}
	return s.removeTree(p)
}

func (s *sftpClient) removeTree(dir string) error {
	fis, err := s.c.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, fi := range fis {
		p := path.Join(dir, fi.Name())
		if fi.IsDir() {
			if err := s.removeTree(p); err != nil {
				return err
			}
			continue
		}
		if err := s.c.Remove(p); err != nil {
			return err
		}
	}
	return s.c.RemoveDirectory(dir)
}
