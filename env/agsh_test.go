package env

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agshpolicy "github.com/skoowoo/agsh/policy"
	agshrt "github.com/skoowoo/agsh/runtime"
)

func TestAgshExecReadOnlyBlocksDynamicBypassAndRedirects(t *testing.T) {
	ws := t.TempDir()
	keep := filepath.Join(ws, "keep.txt")
	if err := os.WriteFile(keep, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		ReadOnly:   true,
	})
	if err != nil {
		t.Fatalf("NewAgshExec: %v", err)
	}
	defer exec.Close()

	// Read-only command succeeds.
	res, err := exec.Run(context.Background(), ExecRequest{Command: "cat keep.txt"})
	if err != nil || res.ExitCode != 0 || res.Stdout != "ok" {
		t.Fatalf("cat failed: res=%+v err=%v", res, err)
	}

	// Dynamic variable bypass blocked at runtime after expansion.
	res, err = exec.Run(context.Background(), ExecRequest{Command: "CMD=rm; $CMD keep.txt"})
	if err != nil {
		t.Fatalf("policy denial should return exit 126 with nil err, got %v", err)
	}
	if res.ExitCode != 126 || !strings.Contains(res.Stderr, "agsh policy") {
		t.Fatalf("expected exit 126 policy denial, got %+v", res)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("keep.txt should still exist: %v", err)
	}

	// Write redirection blocked in readonly mode.
	res, err = exec.Run(context.Background(), ExecRequest{Command: "echo pwn > new.txt"})
	if err != nil || res.ExitCode != 126 {
		t.Fatalf("expected write redirect denial, got res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt should not have been created")
	}
}

func TestAgshExecModeSafeApprover(t *testing.T) {
	ws := t.TempDir()
	var asked [][]string

	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agshpolicy.ModeSafe,
		ModeSet:    true,
		Approver: agshrt.ApproverFunc(func(_ context.Context, req agshrt.ApprovalRequest) (bool, error) {
			asked = append(asked, append([]string(nil), req.Argv...))
			return len(req.Argv) > 0 && req.Argv[0] == "touch", nil
		}),
	})
	if err != nil {
		t.Fatalf("NewAgshExec: %v", err)
	}
	defer exec.Close()

	// Dynamic command resolves to ["touch", "ok.txt"] before approval.
	res, err := exec.Run(context.Background(), ExecRequest{Command: "CMD=touch; $CMD ok.txt"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("approved touch failed: res=%+v err=%v", res, err)
	}
	if len(asked) != 1 || strings.Join(asked[0], " ") != "touch ok.txt" {
		t.Fatalf("expected post-expansion approval for 'touch ok.txt', got %v", asked)
	}
}

func TestAgshExecWorkspaceBoundaryAndSanitization(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd:  ws,
		Mode:        agshpolicy.ModeBypass,
		ModeSet:     true,
		OutputLimit: 256,
		ArtifactDir: filepath.Join(ws, "artifacts"),
	})
	if err != nil {
		t.Fatalf("NewAgshExec: %v", err)
	}
	defer exec.Close()

	// Write inside workspace works and ANSI sequences are stripped.
	res, err := exec.Run(context.Background(), ExecRequest{Command: `printf '\033[32mhello\033[0m\n' > msg.txt && cat msg.txt`})
	if err != nil || res.ExitCode != 0 || res.Stdout != "hello\n" {
		t.Fatalf("expected clean output inside workspace, got res=%+v err=%v", res, err)
	}

	// Redirect write outside workspace blocked by PathGuard.
	res, err = exec.Run(context.Background(), ExecRequest{Command: `echo bad > "` + filepath.Join(outside, "escape.txt") + `"`})
	if err != nil || res.ExitCode != 126 {
		t.Fatalf("expected outside write denial, got res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("escape.txt must not be created outside workspace")
	}

	// Timeout cleanly kills child process and returns DeadlineExceeded.
	res, err = exec.Run(context.Background(), ExecRequest{
		Command: "sleep 10",
		Timeout: 150 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got err=%v res=%+v", err, res)
	}
}

func TestAgshExecStatefulMode(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agshpolicy.ModeBypass,
		ModeSet:    true,
		Stateful:   true,
	})
	if err != nil {
		t.Fatalf("NewAgshExec: %v", err)
	}
	defer exec.Close()

	res1, err := exec.Run(context.Background(), ExecRequest{Command: "export AX_VAL=42; cd sub"})
	if err != nil || res1.ExitCode != 0 {
		t.Fatalf("run1 failed: res=%+v err=%v", res1, err)
	}
	res2, err := exec.Run(context.Background(), ExecRequest{Command: `echo "$AX_VAL:$(basename "$PWD")"`})
	if err != nil || res2.ExitCode != 0 || strings.TrimSpace(res2.Stdout) != "42:sub" {
		t.Fatalf("state not preserved: res=%+v err=%v", res2, err)
	}
}
