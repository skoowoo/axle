package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLocalFSRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("classified"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	fs := NewLocalFS(root)
	if _, err := fs.ReadFile("escape/secret.txt"); err == nil {
		t.Fatal("expected symlink escape to be rejected")
	}
	if err := fs.WriteFile("escape/pwned.txt", []byte("nope"), 0o644); err == nil {
		t.Fatal("expected symlink write escape to be rejected")
	}
}
