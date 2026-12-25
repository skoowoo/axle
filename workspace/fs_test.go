package workspace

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

func TestLocalFSReadOnlyDirsAllowReadAndDenyWrite(t *testing.T) {
	cwd := t.TempDir()
	roDir := t.TempDir()
	skillFile := filepath.Join(roDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("readonly-skill"), 0o644); err != nil {
		t.Fatal(err)
	}

	fs := NewLocalFS(cwd).WithReadOnlyDirs(roDir)
	data, err := fs.ReadFile(skillFile)
	if err != nil || string(data) != "readonly-skill" {
		t.Fatalf("expected read-only dir to be readable, got %q err=%v", string(data), err)
	}
	if err := fs.WriteFile(skillFile, []byte("tampered"), 0o644); err == nil {
		t.Fatal("expected write to read-only dir to be rejected")
	}
	if err := fs.WriteFile("ok.txt", []byte("writable"), 0o644); err != nil {
		t.Fatalf("expected cwd to remain writable, got: %v", err)
	}
}
