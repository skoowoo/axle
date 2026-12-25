package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDenyDirsBlocksPrivateTree(t *testing.T) {
	root := t.TempDir()
	note := filepath.Join(root, "hello.md")
	if err := os.WriteFile(note, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretDir := filepath.Join(root, ".secret")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(secretDir, "meta.db")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	fs := DenyDirs(NewLocalFS(root), secretDir)
	if _, err := fs.ReadFile("hello.md"); err != nil {
		t.Fatalf("allowed read: %v", err)
	}
	if _, err := fs.ReadFile(".secret/meta.db"); err == nil {
		t.Fatal("expected denied read to fail")
	}
	if err := fs.WriteFile(".secret/meta.db", []byte("x"), 0o600); err == nil {
		t.Fatal("expected denied write to fail")
	}

	var seen []string
	if err := fs.Walk("", func(path string, isDir bool) error {
		seen = append(seen, path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range seen {
		if filepath.Base(p) == ".secret" || filepath.Base(filepath.Dir(p)) == ".secret" {
			t.Fatalf("walk leaked denied path %s", p)
		}
	}
}
