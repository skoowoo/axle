package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type FS interface {
	Resolve(path string) (string, error)
	Open(path string) (io.ReadCloser, error)
	Stat(path string) (fs.FileInfo, error)
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm fs.FileMode) error
	Walk(root string, fn func(path string, isDir bool) error) error
}

type ExecRequest struct {
	Command string
	Cwd     string
	Timeout time.Duration
	Env     []string
}

type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type Exec interface {
	Run(ctx context.Context, req ExecRequest) (ExecResult, error)
}

const defaultExecOutputLimit = 1 << 20

// LocalFS restricts file access to cwd and optional extra allowed roots.
type LocalFS struct {
	cwd          string
	allowDirs    []string
	readOnlyDirs []string
}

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

// WithReadOnlyDirs grants read/stat/walk access to additional directories without allowing writes.
// Useful for external skill directories or shared reference roots outside the writable workspace.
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

func (l *LocalFS) Resolve(p string) (string, error) {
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
	if !l.isAllowed(real) {
		return "", fmt.Errorf("path %q is outside allowed workspace directories", p)
	}
	return real, nil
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

func (l *LocalFS) isAllowed(abs string) bool {
	return inAnyRoot(abs, l.allowDirs) || inAnyRoot(abs, l.readOnlyDirs)
}

func (l *LocalFS) isWritable(abs string) bool {
	return inAnyRoot(abs, l.allowDirs)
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
	abs, err := l.Resolve(p)
	if err != nil {
		return err
	}
	if !l.isWritable(abs) {
		return fmt.Errorf("path %q is in a read-only directory", p)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	if resolved, err := l.Resolve(p); err != nil {
		return err
	} else {
		if !l.isWritable(resolved) {
			return fmt.Errorf("path %q is in a read-only directory", p)
		}
		abs = resolved
	}
	return writeFileAtomic(abs, data, perm)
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

func (l *LocalFS) Walk(root string, fn func(path string, isDir bool) error) error {
	if strings.TrimSpace(root) == "" {
		root = l.cwd
	}
	abs, err := l.Resolve(root)
	if err != nil {
		return err
	}
	ig := &ignorer{}
	l.loadParentIgnores(ig, abs)
	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			real, rerr := filepath.EvalSymlinks(p)
			if rerr != nil || !l.isAllowed(real) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".DS_Store" {
				return filepath.SkipDir
			}
		}
		ig.sync(p)
		if p != abs && ig.ignored(p, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			ig.pushDir(p)
		}
		return fn(p, d.IsDir())
	})
}

func (l *LocalFS) loadParentIgnores(ig *ignorer, walkRoot string) {
	var dirs []string
	for dir := filepath.Dir(walkRoot); l.isAllowed(dir); dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		ig.pushDir(dirs[i])
	}
}

// LocalExec executes shell commands using the host OS shell.
type LocalExec struct {
	DefaultCwd     string
	DefaultTimeout time.Duration
	OutputLimit    int
	BaseEnv        []string
}

func (l *LocalExec) Run(ctx context.Context, req ExecRequest) (ExecResult, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = l.DefaultTimeout
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd.exe", "/C", req.Command)
	} else {
		cmd = exec.Command("/bin/sh", "-c", req.Command)
	}
	setProcessGroup(cmd)
	cwd := req.Cwd
	if cwd == "" {
		cwd = l.DefaultCwd
	}
	if cwd != "" {
		cmd.Dir = cwd
	}
	if len(req.Env) > 0 {
		if len(l.BaseEnv) > 0 {
			env := make([]string, 0, len(l.BaseEnv)+len(req.Env))
			env = append(env, l.BaseEnv...)
			env = append(env, req.Env...)
			cmd.Env = env
		} else {
			cmd.Env = req.Env
		}
	} else if len(l.BaseEnv) > 0 {
		cmd.Env = l.BaseEnv
	}

	limit := l.OutputLimit
	if limit <= 0 {
		limit = defaultExecOutputLimit
	}
	stdout := &capBuffer{max: limit}
	stderr := &capBuffer{max: limit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return ExecResult{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var err error
	select {
	case err = <-done:
	case <-runCtx.Done():
		killProcessGroup(cmd)
		err = <-done
		res := ExecResult{Stdout: stdout.String(), Stderr: stderr.String()}
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				res.ExitCode = exitErr.ExitCode()
			}
		}
		if res.ExitCode == 0 {
			res.ExitCode = -1
		}
		return res, runCtx.Err()
	}

	res := ExecResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return res, err
	}
	return res, nil
}

type capBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *capBuffer) Write(p []byte) (int, error) {
	remain := c.max - c.buf.Len()
	if remain <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > remain {
		_, _ = c.buf.Write(p[:remain])
		c.truncated = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *capBuffer) String() string {
	s := c.buf.String()
	if c.truncated {
		s += "\n... [output truncated] ..."
	}
	return s
}

var _ io.Writer = (*capBuffer)(nil)

// MemFS is an in-memory FS implementation for deterministic tests and dry-runs.
type MemFS struct {
	mu    sync.RWMutex
	files map[string][]byte
}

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

func (m *MemFS) Walk(root string, fn func(path string, isDir bool) error) error {
	prefix := "/"
	if strings.TrimSpace(root) != "" {
		prefix = filepath.Clean("/" + strings.TrimPrefix(root, "/"))
	}
	m.mu.RLock()
	paths := make([]string, 0, len(m.files))
	for k := range m.files {
		if prefix == "/" || k == prefix || strings.HasPrefix(k, prefix+"/") {
			paths = append(paths, k)
		}
	}
	m.mu.RUnlock()
	for _, p := range paths {
		if err := fn(p, false); err != nil {
			return err
		}
	}
	return nil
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
