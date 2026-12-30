// Package workspace provides filesystem and shell execution adapters for Axle tools.
package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agsh"
)

// --- FS Port ---

type FS interface {
	Resolve(path string) (string, error)
	Open(path string) (io.ReadCloser, error)
	Stat(path string) (fs.FileInfo, error)
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm fs.FileMode) error
}

// WriteResolver is an optional FS extension that resolves a path for writing.
// write/edit tools use it when present so read-only Resolve cannot authorize a write.
type WriteResolver interface {
	ResolveWrite(path string) (string, error)
}

// ResolveWrite resolves path for a write. FS implementations that also implement
// WriteResolver use write-side checks; others fall back to Resolve.
func ResolveWrite(fsys FS, path string) (string, error) {
	if wr, ok := fsys.(WriteResolver); ok {
		return wr.ResolveWrite(path)
	}
	return fsys.Resolve(path)
}

// --- LocalFS ---

// LocalFS restricts file access to cwd and optional extra allowed roots.
// When bound to an agsh.PathGuard via WithPathGuard, PathGuard is the single
// authority for all read/write boundaries across read, edit, write, and bash.
type LocalFS struct {
	cwd          string
	allowDirs    []string
	readOnlyDirs []string
	pathGuard    *agsh.PathGuard
}

var (
	_ FS            = (*LocalFS)(nil)
	_ WriteResolver = (*LocalFS)(nil)
)

func NewLocalFS(cwd string, extraDirs ...string) *LocalFS {
	roots := []string{realRoot(cwd)}
	for _, d := range extraDirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		roots = append(roots, realRoot(d))
	}
	return &LocalFS{cwd: roots[0], allowDirs: roots}
}

// WithPathGuard binds an agsh.PathGuard so LocalFS honors declarative agsh path
// rules (allow_read, allow_write, deny_read, deny_write, deny_sensitive_paths).
func (l *LocalFS) WithPathGuard(pg *agsh.PathGuard) *LocalFS {
	l.pathGuard = pg
	return l
}

// WithReadOnlyDirs grants read/stat/walk access to additional directories without allowing writes
// when LocalFS is used standalone (without a bound PathGuard).
func (l *LocalFS) WithReadOnlyDirs(dirs ...string) *LocalFS {
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		l.readOnlyDirs = append(l.readOnlyDirs, realRoot(d))
	}
	return l
}

func (l *LocalFS) Resolve(p string) (string, error) {
	return l.resolveForOp(p, agsh.FileRead)
}

// ResolveWrite resolves p for a write using PathGuard FileWrite checks.
func (l *LocalFS) ResolveWrite(p string) (string, error) {
	return l.resolveForWrite(p)
}

func (l *LocalFS) Open(p string) (io.ReadCloser, error) {
	abs, err := l.Resolve(p)
	if err != nil {
		return nil, err
	}
	return os.Open(abs)
}

func (l *LocalFS) Stat(p string) (fs.FileInfo, error) {
	abs, err := l.Resolve(p)
	if err != nil {
		return nil, err
	}
	return os.Stat(abs)
}

func (l *LocalFS) ReadFile(p string) ([]byte, error) {
	f, err := l.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func (l *LocalFS) WriteFile(p string, data []byte, perm fs.FileMode) error {
	abs, err := l.resolveForWrite(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	resolved, err := l.resolveForWrite(p)
	if err != nil {
		return err
	}
	return writeFileAtomic(resolved, data, perm)
}

func (l *LocalFS) resolveForWrite(p string) (string, error) {
	return l.resolveForOp(p, agsh.FileWrite)
}

func (l *LocalFS) resolveForOp(p string, op agsh.FileOp) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("empty path")
	}
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(l.cwd, abs)
	}
	real, err := realPath(abs)
	if err != nil {
		return "", err
	}
	if l.pathGuard != nil {
		chk := l.pathGuard.Check(agsh.FileRequest{Path: real, Op: op, Cwd: l.cwd})
		if !chk.Allowed {
			return "", errors.New(chk.Reason)
		}
		return real, nil
	}
	if op == agsh.FileWrite {
		if inAnyRoot(real, l.readOnlyDirs) && !inAnyRoot(real, l.allowDirs) {
			return "", fmt.Errorf("path %q is in a read-only directory", p)
		}
		if !inAnyRoot(real, l.allowDirs) {
			return "", fmt.Errorf("path %q is outside allowed workspace directories", p)
		}
		return real, nil
	}
	if !l.isAllowed(real) {
		return "", fmt.Errorf("path %q is outside allowed workspace directories", p)
	}
	return real, nil
}

func (l *LocalFS) isAllowed(abs string) bool {
	return inAnyRoot(abs, l.allowDirs) || inAnyRoot(abs, l.readOnlyDirs)
}

func realRoot(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	cur := abs
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func inAnyRoot(abs string, roots []string) bool {
	for _, root := range roots {
		rel, err := filepath.Rel(root, abs)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func writeFileAtomic(abs string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(abs)
	tmp, err := os.CreateTemp(dir, ".axle-write-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		_ = os.Remove(abs)
		return os.Rename(tmpName, abs)
	}
	return nil
}

// --- MemFS ---

// MemFS is an in-memory FS implementation for deterministic tests and dry-runs.
type MemFS struct {
	mu    sync.RWMutex
	files map[string][]byte
}

var (
	_ FS            = (*MemFS)(nil)
	_ WriteResolver = (*MemFS)(nil)
)

func NewMemFS(initial map[string]string) *MemFS {
	m := &MemFS{files: map[string][]byte{}}
	for k, v := range initial {
		m.files[filepath.Clean("/"+strings.TrimPrefix(k, "/"))] = []byte(v)
	}
	return m
}

func (m *MemFS) Resolve(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("empty path")
	}
	return filepath.Clean("/" + strings.TrimPrefix(p, "/")), nil
}

func (m *MemFS) ResolveWrite(p string) (string, error) {
	return m.Resolve(p)
}

func (m *MemFS) Open(p string) (io.ReadCloser, error) {
	data, err := m.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *MemFS) Stat(p string) (fs.FileInfo, error) {
	key, err := m.Resolve(p)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.files[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return memInfo{name: filepath.Base(key), size: int64(len(b))}, nil
}

func (m *MemFS) ReadFile(p string) ([]byte, error) {
	key, err := m.Resolve(p)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.files[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out, nil
}

func (m *MemFS) WriteFile(p string, data []byte, _ fs.FileMode) error {
	key, err := m.Resolve(p)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	m.files[key] = cp
	return nil
}

func (m *MemFS) Snapshot() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]string, len(m.files))
	for k, v := range m.files {
		out[k] = string(v)
	}
	return out
}

type memInfo struct {
	name string
	size int64
}

func (m memInfo) Name() string       { return m.name }
func (m memInfo) Size() int64        { return m.size }
func (m memInfo) Mode() fs.FileMode  { return 0o644 }
func (m memInfo) ModTime() time.Time { return time.Time{} }
func (m memInfo) IsDir() bool        { return false }
func (m memInfo) Sys() any           { return nil }
