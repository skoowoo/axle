package workspace

import (
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
)

type denyFS struct {
	inner FS
	deny  []string
}

// DenyDirs wraps fs and rejects any resolved path inside the given directories.
// Walk skips denied trees instead of descending into them.
func DenyDirs(inner FS, dirs ...string) FS {
	if inner == nil {
		return nil
	}
	var deny []string
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		deny = append(deny, resolveDenyRoot(dir))
	}
	if len(deny) == 0 {
		return inner
	}
	return denyFS{inner: inner, deny: deny}
}

func resolveDenyRoot(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	parent, base := filepath.Dir(dir), filepath.Base(dir)
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Clean(filepath.Join(resolved, base))
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

func (d denyFS) denied(abs string) bool {
	abs = filepath.Clean(abs)
	for _, deny := range d.deny {
		if abs == deny {
			return true
		}
		rel, err := filepath.Rel(deny, abs)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (d denyFS) Resolve(path string) (string, error) {
	abs, err := d.inner.Resolve(path)
	if err != nil {
		return "", err
	}
	if d.denied(abs) {
		return "", fmt.Errorf("path %q is inside a denied directory", path)
	}
	return abs, nil
}

func (d denyFS) Open(path string) (io.ReadCloser, error) {
	if _, err := d.Resolve(path); err != nil {
		return nil, err
	}
	return d.inner.Open(path)
}

func (d denyFS) Stat(path string) (fs.FileInfo, error) {
	if _, err := d.Resolve(path); err != nil {
		return nil, err
	}
	return d.inner.Stat(path)
}

func (d denyFS) ReadFile(path string) ([]byte, error) {
	if _, err := d.Resolve(path); err != nil {
		return nil, err
	}
	return d.inner.ReadFile(path)
}

func (d denyFS) WriteFile(path string, data []byte, perm fs.FileMode) error {
	if _, err := d.Resolve(path); err != nil {
		return err
	}
	return d.inner.WriteFile(path, data, perm)
}

func (d denyFS) Walk(root string, fn func(path string, isDir bool) error) error {
	if strings.TrimSpace(root) != "" {
		if _, err := d.Resolve(root); err != nil {
			return err
		}
	}
	return d.inner.Walk(root, func(path string, isDir bool) error {
		abs, err := d.inner.Resolve(path)
		if err != nil {
			abs = path
		}
		if d.denied(abs) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		return fn(path, isDir)
	})
}
