//go:build darwin

package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSeatbeltKernelEnforcement(t *testing.T) {
	sb := Seatbelt{}
	caps := sb.Capabilities()
	if !caps.Available || !caps.Enforcing {
		t.Skipf("skipping live Seatbelt kernel test (not enforcing in current environment: %s)", caps.Detail)
	}

	ws := t.TempDir()
	outside := t.TempDir()
	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "id_rsa")
	if err := os.WriteFile(secretFile, []byte("TOP_SECRET_KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitHooksDir := filepath.Join(ws, ".git", "hooks")
	if err := os.MkdirAll(gitHooksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	prof := Profile{
		WorkspaceRoot:    ws,
		Dir:              ws,
		AllowWrite:       true,
		DenyTempWrite:    true, // explicitly verify workspace-only write containment
		DefaultReadDeny:  false,
		DeniedReadPaths:  []string{secretDir},
		DeniedWritePaths: []string{gitHooksDir, filepath.Join(ws, ".git", "config")},
		Network:          NetworkNone,
	}

	runSandboxed := func(bin string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(context.Background(), bin, args...)
		cmd.Dir = ws
		wrapped, err := sb.WrapCommand(context.Background(), cmd, prof)
		if err != nil {
			t.Fatalf("WrapCommand: %v", err)
		}
		return wrapped.CombinedOutput()
	}

	// 1. Writing inside workspace must succeed.
	insideFile := filepath.Join(ws, "allowed.txt")
	if out, err := runSandboxed("/usr/bin/touch", insideFile); err != nil {
		t.Fatalf("touch inside workspace failed: %v (%s)", err, string(out))
	}

	// 2. Writing outside workspace must be blocked by the macOS kernel.
	outsideFile := filepath.Join(outside, "escaped.txt")
	if out, err := runSandboxed("/usr/bin/touch", outsideFile); err == nil {
		t.Fatalf("kernel should have blocked write outside workspace (out=%s)", string(out))
	}
	if _, err := os.Stat(outsideFile); !os.IsNotExist(err) {
		t.Fatalf("outside file should not exist")
	}

	// 3. Writing to .git/hooks and .git/config inside workspace must be blocked by the macOS kernel.
	hookFile := filepath.Join(gitHooksDir, "pre-commit")
	if out, err := runSandboxed("/usr/bin/touch", hookFile); err == nil {
		t.Fatalf("kernel should have blocked write to .git/hooks (out=%s)", string(out))
	}
	if _, err := os.Stat(hookFile); !os.IsNotExist(err) {
		t.Fatalf(".git/hooks/pre-commit should not exist")
	}
	gitConfig := filepath.Join(ws, ".git", "config")
	if out, err := runSandboxed("/usr/bin/touch", gitConfig); err == nil {
		t.Fatalf("kernel should have blocked write to .git/config (out=%s)", string(out))
	}
	if _, err := os.Stat(gitConfig); !os.IsNotExist(err) {
		t.Fatalf(".git/config should not exist")
	}

	// 4. Reading a denied sensitive file must be blocked by the macOS kernel.
	if out, err := runSandboxed("/bin/cat", secretFile); err == nil {
		t.Fatalf("kernel should have blocked read of sensitive file (out=%s)", string(out))
	}

	// 5. NetworkNone must block outbound TCP connections at kernel level.
	if out, err := runSandboxed("/usr/bin/nc", "-z", "-w", "1", "1.1.1.1", "80"); err == nil {
		t.Fatalf("kernel should have blocked outbound TCP under NetworkNone (out=%s)", string(out))
	}
}

func TestSeatbeltKernelDefaultReadDeny(t *testing.T) {
	sb := Seatbelt{}
	caps := sb.Capabilities()
	if !caps.Available || !caps.Enforcing {
		t.Skipf("skipping live Seatbelt kernel test (not enforcing in current environment: %s)", caps.Detail)
	}

	ws := t.TempDir()
	outside := t.TempDir()
	allowed := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "in.txt"), []byte("in-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("out-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(allowed, "ref.txt"), []byte("ref-ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	prof := Profile{
		WorkspaceRoot:   ws,
		Dir:             ws,
		AllowWrite:      true,
		DefaultReadDeny: true,
		DenyTempWrite:   true,
		DenyCacheWrite:  true,
		ReadablePaths:   []string{allowed},
		Network:         NetworkNone,
	}
	runSandboxed := func(bin string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(context.Background(), bin, args...)
		cmd.Dir = ws
		wrapped, err := sb.WrapCommand(context.Background(), cmd, prof)
		if err != nil {
			t.Fatalf("WrapCommand: %v", err)
		}
		return wrapped.CombinedOutput()
	}

	if out, err := runSandboxed("/bin/cat", filepath.Join(ws, "in.txt")); err != nil || string(out) != "in-ok" {
		t.Fatalf("read inside workspace failed: err=%v out=%q", err, string(out))
	}
	if out, err := runSandboxed("/bin/cat", filepath.Join(allowed, "ref.txt")); err != nil || string(out) != "ref-ok" {
		t.Fatalf("read inside ReadablePaths failed: err=%v out=%q", err, string(out))
	}
	if out, err := runSandboxed("/bin/ls", outside); err == nil {
		t.Fatalf("kernel should have blocked ls outside workspace (out=%s)", string(out))
	}
	if out, err := runSandboxed("/bin/cat", filepath.Join(outside, "secret.txt")); err == nil {
		t.Fatalf("kernel should have blocked cat outside workspace (out=%s)", string(out))
	}
}
