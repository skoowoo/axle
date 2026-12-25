package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLocalFSWalkHonorsGitignore(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("skip/\n*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "skip"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"keep.go":          "package keep\n",
		"noise.log":        "log\n",
		"skip/hidden.go":   "package hidden\n",
		"nested/keep.go":   "package nested\n",
		"nested/trace.log": "log\n",
	}
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	fs := NewLocalFS(root)
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	if err := fs.Walk(".", func(path string, isDir bool) error {
		if isDir {
			return nil
		}
		rel, err := filepath.Rel(resolvedRoot, path)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, filepath.ToSlash(rel))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range seen {
		got[p] = true
	}
	for _, want := range []string{".gitignore", "keep.go", "nested/keep.go"} {
		if !got[want] {
			t.Errorf("missing %s in %v", want, seen)
		}
	}
	for _, ban := range []string{"noise.log", "skip/hidden.go", "nested/trace.log"} {
		if got[ban] {
			t.Errorf("ignored path still walked: %s", ban)
		}
	}
}

func TestLocalFSOpenHonorsSandbox(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("classified"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	fs := NewLocalFS(root)
	if _, err := fs.Open("escape/secret.txt"); err == nil {
		t.Fatal("expected Open to reject symlink escape")
	}
}
