//go:build unix

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

func TestBackgroundJobsStatelessOSProcessLifecycle(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, false, ws, func(c *Config) {
		// Short per-Run timeout proves background jobs outlive individual Run deadlines.
		c.Timeout = 150 * time.Millisecond
	})
	defer sh.Close()

	// 1. Start background job with standard redirection; Result.BackgroundJobs reports real OS PID.
	rStart := sh.Run(context.Background(), `sh -c 'echo ready; sleep 30' > bg.log 2>&1 &`)
	if rStart.ExitCode != 0 || rStart.TimedOut {
		t.Fatalf("start bg job failed: %+v", rStart)
	}
	if len(rStart.BackgroundJobs) != 1 || rStart.BackgroundJobs[0].PID <= 0 || rStart.BackgroundJobs[0].Job != 1 {
		t.Fatalf("expected 1 background OS job with real PID, got %+v", rStart.BackgroundJobs)
	}
	pid1 := rStart.BackgroundJobs[0].PID
	if err := syscall.Kill(pid1, 0); err != nil {
		t.Fatalf("reported PID %d is not a live OS process: %v", pid1, err)
	}

	// Wait past the per-Run timeout to verify the OS process survives across stateless Runs.
	waitForFileContains(t, filepath.Join(ws, "bg.log"), "ready", 2*time.Second)
	time.Sleep(200 * time.Millisecond)

	// 2. Next stateless Run sees the job via `jobs`, `jobs -l`, `jobs -p` (real OS PID), and `kill -0 <pid>`.
	rJobs := sh.Run(context.Background(), `jobs`)
	if rJobs.ExitCode != 0 || !strings.Contains(rJobs.Stdout.Text, "Running") || !strings.Contains(rJobs.Stdout.Text, fmt.Sprintf("pid=%d", pid1)) {
		t.Fatalf("expected running job with real pid in `jobs`, got %+v", rJobs)
	}
	rJobsL := sh.Run(context.Background(), `jobs -l`)
	if rJobsL.ExitCode != 0 || !strings.Contains(rJobsL.Stdout.Text, fmt.Sprintf("pid=%d", pid1)) {
		t.Fatalf("expected `jobs -l` to list job with PID %d, got %+v", pid1, rJobsL)
	}
	rJobsP := sh.Run(context.Background(), `jobs -p`)
	if rJobsP.ExitCode != 0 || strings.TrimSpace(rJobsP.Stdout.Text) != strconv.Itoa(pid1) {
		t.Fatalf("expected `jobs -p` to print %d, got %+v", pid1, rJobsP)
	}
	if rProbe := sh.Run(context.Background(), fmt.Sprintf(`kill -0 %d`, pid1)); rProbe.ExitCode != 0 {
		t.Fatalf("expected kill -0 %d to succeed while running, got %+v", pid1, rProbe)
	}

	// 3. Unredirected noisy background job must not race with or leak into subsequent Run output.
	rNoisy := sh.Run(context.Background(), `sh -c 'i=0; while [ $i -lt 50 ]; do echo noise-$i; sleep 0.01; i=$((i+1)); done' &`)
	if rNoisy.ExitCode != 0 || len(rNoisy.BackgroundJobs) != 1 {
		t.Fatalf("start noisy bg job failed: %+v", rNoisy)
	}
	pid2 := rNoisy.BackgroundJobs[0].PID
	time.Sleep(40 * time.Millisecond)
	rClean := sh.Run(context.Background(), `echo clean-only`)
	if rClean.ExitCode != 0 || rClean.Stdout.Text != "clean-only\n" {
		t.Fatalf("background output leaked into foreground Run: got %q", rClean.Stdout.Text)
	}

	// 4. Stop job 1 with `kill <pid1> && wait <pid1>`, and job 2 immediately with `kill -9 %2 && wait %2`.
	if rKill1 := sh.Run(context.Background(), fmt.Sprintf(`kill %d && wait %d`, pid1, pid1)); rKill1.TimedOut {
		t.Fatalf("kill/wait %d timed out: %+v", pid1, rKill1)
	}
	waitForProcessDead(t, pid1, 2*time.Second)

	kill9Start := time.Now()
	if rKill2 := sh.Run(context.Background(), `kill -9 %2 && wait %2`); rKill2.TimedOut {
		t.Fatalf("kill -9 %%2 timed out: %+v", rKill2)
	}
	if elapsed := time.Since(kill9Start); elapsed > time.Second {
		t.Fatalf("kill -9 %%2 took too long (%s), expected immediate SIGKILL", elapsed)
	}
	waitForProcessDead(t, pid2, 2*time.Second)

	if rDead := sh.Run(context.Background(), fmt.Sprintf(`kill -0 %d`, pid1)); rDead.ExitCode == 0 {
		t.Fatalf("expected kill -0 %d to fail after stop, got %+v", pid1, rDead)
	}
}

func TestBackgroundKillConfinedToOwnedJobs(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, false, ws)
	defer sh.Close()

	// Attempting to signal an unrelated host PID (our own test process) via builtin kill must fail.
	r := sh.Run(context.Background(), fmt.Sprintf(`kill -0 %d`, os.Getpid()))
	if r.ExitCode == 0 || !strings.Contains(r.Stderr.Text, "no such job") {
		t.Fatalf("expected kill builtin to reject unrelated host PID, got %+v", r)
	}
}

func TestBackgroundSameScriptDollarBangKillAndWait(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, false, ws)
	defer sh.Close()

	// Within the same Run, $! (mvdan/sh virtual ID "g1") still works with kill & wait,
	// and since the job already exited before Run returned, Result.BackgroundJobs stays empty.
	r := sh.Run(context.Background(), `sleep 30 & PID=$!; kill "$PID" && wait "$PID"`)
	if r.TimedOut || strings.Contains(r.Stderr.Text, "no such job") {
		t.Fatalf("same-script $! kill/wait failed: %+v", r)
	}
	if len(r.BackgroundJobs) != 0 {
		t.Fatalf("expected already-exited background job omitted from Result.BackgroundJobs, got %+v", r.BackgroundJobs)
	}
	// Completed and waited jobs are pruned from the registry so memory stays bounded.
	if rem := sh.jobs.listAll(); len(rem) != 0 {
		t.Fatalf("expected completed+waited job pruned from bgRegistry, got %+v", rem)
	}
}

func TestShellConcurrentRunResetAndClose(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, false, ws)

	// Start a background job, then Reset() concurrently with Runs and verify cleanup.
	r1 := sh.Run(context.Background(), `sleep 30 &`)
	if r1.ExitCode != 0 || len(r1.BackgroundJobs) != 1 {
		t.Fatalf("start bg failed: %+v", r1)
	}
	pid1 := r1.BackgroundJobs[0].PID

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sh.Run(context.Background(), `echo ok`)
		}()
	}
	sh.Reset()
	wg.Wait()
	waitForProcessDead(t, pid1, 2*time.Second)

	// Shell remains usable after Reset().
	rAfterReset := sh.Run(context.Background(), `sleep 30 &`)
	if rAfterReset.ExitCode != 0 || len(rAfterReset.BackgroundJobs) != 1 {
		t.Fatalf("Run after Reset failed: %+v", rAfterReset)
	}
	pid2 := rAfterReset.BackgroundJobs[0].PID

	// Concurrent Close() calls must be race-free and terminate all surviving background jobs.
	var closeWG sync.WaitGroup
	for i := 0; i < 3; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			_ = sh.Close()
		}()
	}
	closeWG.Wait()
	waitForProcessDead(t, pid2, 2*time.Second)

	// Run after Close fails cleanly instead of executing with a dead background context.
	rClosed := sh.Run(context.Background(), `echo should-fail`)
	if rClosed.ExitCode == 0 || !strings.Contains(rClosed.Stderr.Text, "shell is closed") {
		t.Fatalf("expected Run after Close to fail cleanly, got %+v", rClosed)
	}
}

func TestBackgroundJobsNohupSandboxAndCloseCleanup(t *testing.T) {
	ws := t.TempDir()
	sb := sandbox.Auto()
	sh := newTestShell(t, false, ws, func(c *Config) {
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
	if len(res.BackgroundJobs) == 1 && res.BackgroundJobs[0].PID != pid {
		t.Fatalf("expected BackgroundJobs[0].PID (%d) to match child $$ (%d)", res.BackgroundJobs[0].PID, pid)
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

func TestBackgroundJobLateHookFailsClosedViaForegroundContext(t *testing.T) {
	ws := t.TempDir()
	var prompted atomic.Int32
	sh := newTestShell(t, false, ws, func(c *Config) {
		c.BeforeExec = func(ctx context.Context, ev ExecEvent) error {
			if ev.Category == policy.CategoryReadOnly {
				return nil
			}
			_, release, ok := ForegroundContext(ctx)
			if !ok {
				return errors.New("background command cannot prompt after foreground finished")
			}
			defer release()
			prompted.Add(1)
			return nil
		}
	})
	defer sh.Close()

	res := sh.Run(context.Background(), `(sleep 0.08; touch late-blocked.txt) > late.log 2>&1 &`)
	if res.ExitCode != 0 {
		t.Fatalf("launch bg subshell failed: %+v", res)
	}

	sh.WaitBackground()

	if _, err := os.Stat(filepath.Join(ws, "late-blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected late unapproved background command to fail closed, but late-blocked.txt was created")
	}
	if got := prompted.Load(); got != 0 {
		t.Fatalf("expected 0 late prompts after foreground Run returned, got %d", got)
	}
}

func TestBackgroundVirtualJobIDExternalHint(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, false, ws)
	defer sh.Close()

	// 1. Before any background job is started, failing external commands with "g1" emit no hint.
	rBefore := sh.Run(context.Background(), `sh -c 'exit 1' _ g1`)
	if rBefore.ExitCode != 1 || strings.Contains(rBefore.Stderr.Text, "agsh: hint:") {
		t.Fatalf("unexpected hint before any background job: %+v", rBefore)
	}

	// 2. Passing in-script $! (expanded to "g1") to failing external commands emits actionable hint.
	for _, script := range []string{
		`sleep 30 & PID=$!; /bin/kill "$PID"`,
		`sleep 30 & PID=$!; sh -c 'exit 1' _ -p "$PID"`,
		`sleep 30 & PID=$!; sh -c 'exit 1' _ -p"$PID"`,
		`sleep 30 & PID=$!; sh -c 'exit 1' _ --pid="$PID"`,
	} {
		r := sh.Run(context.Background(), script)
		if r.ExitCode == 0 {
			t.Fatalf("%q unexpectedly succeeded: %+v", script, r)
		}
		if !strings.Contains(r.Stderr.Text, `agsh: hint: "g1" is an agsh virtual job ID from $!, not an OS PID`) {
			t.Fatalf("%q missing virtual job ID hint in stderr:\n%s", script, r.Stderr.Text)
		}
	}

	// 3. Succeeding external commands carrying "g1" emit no hint (zero false positives).
	rOk := sh.Run(context.Background(), `sleep 30 & PID=$!; sh -c 'printf "%s\n" "$1"' _ "$PID"`)
	if rOk.ExitCode != 0 || rOk.Stdout.Text != "g1\n" || strings.Contains(rOk.Stderr.Text, "agsh: hint:") {
		t.Fatalf("succeeding external command should not emit hint: %+v", rOk)
	}
}
