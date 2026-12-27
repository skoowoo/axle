//go:build unix

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/skoowoo/axle/agsh/policy"
	"github.com/skoowoo/axle/agsh/sandbox"
)

func waitForFileContains(t *testing.T, path, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), substr) {
			return string(b)
		}
		time.Sleep(15 * time.Millisecond)
	}
	b, _ := os.ReadFile(path)
	t.Fatalf("timed out waiting for %s to contain %q; got %q", path, substr, string(b))
	return ""
}

func waitForProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after %s", pid, timeout)
}

func TestBackgroundJobsStandardSyntax(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, policy.ModeBypass, ws, func(c *Config) {
		// Short per-Run timeout proves background jobs outlive individual Run deadlines.
		c.Timeout = 150 * time.Millisecond
	})
	defer sh.Close()

	// 1. Start background job with standard redirection and capture $!.
	rStart := sh.Run(context.Background(), `sh -c 'echo ready; sleep 30' > bg.log 2>&1 & BG1=$!; echo "$BG1"`)
	if rStart.ExitCode != 0 || rStart.TimedOut {
		t.Fatalf("start bg job failed: %+v", rStart)
	}
	bgID := strings.TrimSpace(rStart.Stdout.Text)
	if bgID == "" {
		t.Fatalf("expected non-empty $! job id, got %+v", rStart)
	}

	// Wait past the per-Run timeout to verify the job stays alive across Run calls.
	waitForFileContains(t, filepath.Join(ws, "bg.log"), "ready", 2*time.Second)
	time.Sleep(200 * time.Millisecond)

	// 2. jobs and kill -0 $BG1 report job as running.
	rJobs := sh.Run(context.Background(), `jobs`)
	if rJobs.ExitCode != 0 || !strings.Contains(rJobs.Stdout.Text, "Running") {
		t.Fatalf("expected running job in `jobs`, got %+v", rJobs)
	}
	if rProbe := sh.Run(context.Background(), `kill -0 "$BG1"`); rProbe.ExitCode != 0 {
		t.Fatalf("expected kill -0 $BG1 to succeed while running, got %+v", rProbe)
	}

	// 3. Unredirected noisy background job must not race with or leak into subsequent Run output.
	rNoisy := sh.Run(context.Background(), `sh -c 'i=0; while [ $i -lt 50 ]; do echo noise-$i; sleep 0.01; i=$((i+1)); done' &`)
	if rNoisy.ExitCode != 0 {
		t.Fatalf("start noisy bg job failed: %+v", rNoisy)
	}
	time.Sleep(40 * time.Millisecond)
	rClean := sh.Run(context.Background(), `echo clean-only`)
	if rClean.ExitCode != 0 || rClean.Stdout.Text != "clean-only\n" {
		t.Fatalf("background output leaked into foreground Run: got %q", rClean.Stdout.Text)
	}

	// 4. Stop job 1 with `kill $BG1` + `wait $BG1`, and job 2 immediately with `kill -9 %2`.
	if rKill1 := sh.Run(context.Background(), `kill "$BG1" && wait "$BG1"`); rKill1.TimedOut {
		t.Fatalf("kill/wait BG1 timed out: %+v", rKill1)
	}
	kill9Start := time.Now()
	if rKill2 := sh.Run(context.Background(), `kill -9 %2 && wait %2`); rKill2.TimedOut {
		t.Fatalf("kill -9 %%2 timed out: %+v", rKill2)
	}
	if elapsed := time.Since(kill9Start); elapsed > time.Second {
		t.Fatalf("kill -9 %%2 took too long (%s), expected immediate SIGKILL", elapsed)
	}
	if rDead := sh.Run(context.Background(), `kill -0 "$BG1"`); rDead.ExitCode == 0 {
		t.Fatalf("expected kill -0 $BG1 to fail after stop, got %+v", rDead)
	}
}

func TestBackgroundJobsNohupSandboxAndCloseCleanup(t *testing.T) {
	ws := t.TempDir()
	sb := sandbox.Auto()
	sh := newTestShell(t, policy.ModeBypass, ws, func(c *Config) {
		c.Sandbox = SandboxConfig{
			Backend: sb,
			Network: sandbox.NetworkLocalhost,
		}
	})

	// Launch a nohup background job that records its real OS PID and spawns a child sleep.
	res := sh.Run(context.Background(), `nohup sh -c 'echo $$ > child.pid; sleep 30' > nohup.log 2>&1 &`)
	if res.ExitCode != 0 {
		t.Fatalf("start nohup bg job failed: %+v", res)
	}
	pidPath := filepath.Join(ws, "child.pid")
	pidText := strings.TrimSpace(waitForFileContains(t, pidPath, "\n", 3*time.Second))
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child pid %q: %v", pidText, err)
	}

	// Process is genuinely running before Close.
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("expected background pid %d to be alive before Close, err=%v", pid, err)
	}

	// Shell.Close must terminate the background process group even under nohup and OS sandbox.
	closeStart := time.Now()
	if err := sh.Close(); err != nil {
		t.Fatalf("Shell.Close: %v", err)
	}
	waitForProcessDead(t, pid, 2*time.Second)
	if elapsed := time.Since(closeStart); elapsed > 4*time.Second {
		t.Fatalf("Shell.Close took unexpectedly long: %s", elapsed)
	}

	// Second Close must be idempotent.
	if err := sh.Close(); err != nil {
		t.Fatalf("second Shell.Close: %v", err)
	}
}

func TestBackgroundJobLateApprovalFailsClosed(t *testing.T) {
	ws := t.TempDir()
	var approvals atomic.Int32
	sh := newTestShell(t, policy.ModeAsk, ws, func(c *Config) {
		c.Approver = ApproverFunc(func(context.Context, ApprovalRequest) (bool, error) {
			approvals.Add(1)
			return true, nil
		})
	})
	defer sh.Close()

	// Sleep briefly in background so the foreground Run finishes BEFORE the
	// dynamic unapproved mutating command executes.
	res := sh.Run(context.Background(), `(sleep 0.08; touch late-blocked.txt) > late.log 2>&1 &`)
	if res.ExitCode != 0 {
		t.Fatalf("launch bg subshell failed: %+v", res)
	}

	sh.WaitBackground()

	if _, err := os.Stat(filepath.Join(ws, "late-blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected late unapproved background command to fail closed, but late-blocked.txt was created")
	}
	if got := approvals.Load(); got != 0 {
		t.Fatalf("expected 0 late approval prompts after foreground Run returned, got %d", got)
	}
}

func TestBackgroundVirtualJobIDExternalHint(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, policy.ModeBypass, ws)
	defer sh.Close()

	// 1. Before any background job is started, failing external commands with "g1" emit no hint.
	rBefore := sh.Run(context.Background(), `sh -c 'exit 1' _ g1`)
	if rBefore.ExitCode != 1 || strings.Contains(rBefore.Stderr.Text, "agsh: hint:") {
		t.Fatalf("unexpected hint before any background job: %+v", rBefore)
	}

	// 2. Start a background job and save $! to a shell variable.
	rStart := sh.Run(context.Background(), `sleep 30 & PID=$!`)
	if rStart.ExitCode != 0 {
		t.Fatalf("start bg failed: %+v", rStart)
	}

	// 3. Passing $PID (expanded to "g1") to failing external commands emits actionable hint
	//    across bare arg, attached -p flag, and --pid= flag forms.
	for _, script := range []string{
		`/bin/kill "$PID"`,
		`sh -c 'exit 1' _ -p "$PID"`,
		`sh -c 'exit 1' _ -p"$PID"`,
		`sh -c 'exit 1' _ --pid="$PID"`,
	} {
		r := sh.Run(context.Background(), script)
		if r.ExitCode == 0 {
			t.Fatalf("%q unexpectedly succeeded: %+v", script, r)
		}
		if !strings.Contains(r.Stderr.Text, `agsh: hint: "g1" is an agsh shell job ID from $!, not an OS PID`) {
			t.Fatalf("%q missing virtual job ID hint in stderr:\n%s", script, r.Stderr.Text)
		}
	}

	// 4. Succeeding external commands carrying "g1" emit no hint (zero false positives).
	rOk := sh.Run(context.Background(), `sh -c 'printf "%s\n" "$1"' _ "$PID"`)
	if rOk.ExitCode != 0 || rOk.Stdout.Text != "g1\n" || strings.Contains(rOk.Stderr.Text, "agsh: hint:") {
		t.Fatalf("succeeding external command should not emit hint: %+v", rOk)
	}

	// 5. Shell builtins still work cleanly with $PID.
	if rKill := sh.Run(context.Background(), `kill "$PID" && wait "$PID"`); rKill.TimedOut || strings.Contains(rKill.Stderr.Text, "agsh: hint:") {
		t.Fatalf("builtin kill/wait failed: %+v", rKill)
	}
}
