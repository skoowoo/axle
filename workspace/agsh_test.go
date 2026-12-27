package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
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

func TestAgshExecModeAskApprover(t *testing.T) {
	ws := t.TempDir()
	var asked [][]string

	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agsh.ModeAsk,
		ModeSet:    true,
		Approver: agsh.ApproverFunc(func(_ context.Context, req agsh.ApprovalRequest) (bool, error) {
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
		Mode:        agsh.ModeBypass,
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
		Mode:       agsh.ModeBypass,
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

func TestAgshExecStatefulCloseWithAuditLog(t *testing.T) {
	ws := t.TempDir()
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")

	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agsh.ModeBypass,
		ModeSet:    true,
		Stateful:   true,
		AuditLog:   auditPath,
	})
	if err != nil {
		t.Fatalf("NewAgshExec: %v", err)
	}
	res, err := exec.Run(context.Background(), ExecRequest{Command: "echo audited"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("run failed: res=%+v err=%v", res, err)
	}
	if err := exec.Close(); err != nil {
		t.Fatalf("first Close returned error (possible double-close on audit sink): %v", err)
	}
	if err := exec.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got: %v", err)
	}
	data, err := os.ReadFile(auditPath)
	if err != nil || len(data) == 0 {
		t.Fatalf("expected non-empty audit log, err=%v len=%d", err, len(data))
	}
}

func TestAgshExecPreflightBatchApproval(t *testing.T) {
	ws := t.TempDir()
	var calls []agsh.ApprovalRequest

	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agsh.ModeAsk,
		ModeSet:    true,
		Approver: agsh.ApproverFunc(func(_ context.Context, req agsh.ApprovalRequest) (bool, error) {
			calls = append(calls, req)
			return true, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	// Two mutating static commands in one chain should ask ONCE as a batch.
	res, err := exec.Run(context.Background(), ExecRequest{Command: "touch a.txt && touch b.txt"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("batch approved command failed: res=%+v err=%v", res, err)
	}
	if len(calls) != 1 || calls[0].Kind != "batch" || len(calls[0].SubItems) != 2 {
		t.Fatalf("expected 1 batch approval with 2 sub-items, got %+v", calls)
	}
	for _, f := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(ws, f)); err != nil {
			t.Fatalf("expected %s to exist: %v", f, err)
		}
	}

	// Rejecting a batch must prevent ALL sub-commands from executing (zero partial side effects).
	ws2 := t.TempDir()
	execDeny, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws2,
		Mode:       agsh.ModeAsk,
		ModeSet:    true,
		Approver: agsh.ApproverFunc(func(_ context.Context, req agsh.ApprovalRequest) (bool, error) {
			return false, &agsh.RejectionError{Reason: "do not split"}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer execDeny.Close()

	resDeny, err := execDeny.Run(context.Background(), ExecRequest{Command: "touch first.txt && touch second.txt"})
	if err != nil || resDeny.ExitCode != 126 {
		t.Fatalf("expected exit 126 batch denial, got res=%+v err=%v", resDeny, err)
	}
	if !strings.Contains(resDeny.Stderr, "user denied approval: do not split") {
		t.Fatalf("expected user rejection feedback in stderr, got %q", resDeny.Stderr)
	}
	if _, err := os.Stat(filepath.Join(ws2, "first.txt")); !os.IsNotExist(err) {
		t.Fatalf("first.txt must not have been created when batch was rejected")
	}
}

func TestAgshExecBlocksGitHooksRedirect(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agsh.ModeBypass,
		ModeSet:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	res, err := exec.Run(context.Background(), ExecRequest{Command: "echo bad > .git/hooks/pre-commit"})
	if err != nil || res.ExitCode != 126 {
		t.Fatalf("expected .git/hooks write redirect denied, got res=%+v err=%v", res, err)
	}
	res2, err := exec.Run(context.Background(), ExecRequest{Command: "echo bad > .git/config"})
	if err != nil || res2.ExitCode != 126 {
		t.Fatalf("expected .git/config write redirect denied, got res=%+v err=%v", res2, err)
	}
}

func TestDefaultAgshFileConfigAutonomyAndBoundaries(t *testing.T) {
	ws := t.TempDir()
	fc := DefaultAgshFileConfig()
	exec, err := NewAgshExec(AgshConfig{
		FileConfig: &fc,
		DefaultCwd: ws,
		Approver:   agsh.DenyApprover{},
	})
	if err != nil {
		t.Fatalf("NewAgshExec default config: %v", err)
	}
	defer exec.Close()

	// Normal workspace writes, single-file rm, and general scripts succeed autonomously.
	res, err := exec.Run(context.Background(), ExecRequest{Command: "mkdir -p sub && echo ok > sub/hello.txt && cat sub/hello.txt && rm sub/hello.txt"})
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "ok" {
		t.Fatalf("expected autonomous workspace write & single-file rm to succeed, got res=%+v err=%v", res, err)
	}
	res2, err := exec.Run(context.Background(), ExecRequest{Command: `sh -c "echo script-ok"`})
	if err != nil || res2.ExitCode != 0 || strings.TrimSpace(res2.Stdout) != "script-ok" {
		t.Fatalf("expected general sh -c to succeed under 8/10 baseline, got res=%+v err=%v", res2, err)
	}

	// Default 8/10 baseline keeps RestrictReads=false (for toolchain frictionlessness)
	// while still enforcing workspace write boundaries and sensitive path denies.
	if fc.Path.RestrictReads {
		t.Fatalf("expected DefaultAgshFileConfig RestrictReads=false")
	}
	if !fc.Path.DenySensitivePaths {
		t.Fatalf("expected DefaultAgshFileConfig DenySensitivePaths=true")
	}
	outsideFile := filepath.Join(string(filepath.Separator), "nonexistent-outside-root", "outside.txt")
	if r, err := exec.Run(context.Background(), ExecRequest{Command: "echo bad > " + outsideFile}); err != nil || r.ExitCode != 126 {
		t.Fatalf("expected outside write redirect blocked, got res=%+v err=%v", r, err)
	}
	tmpFile := filepath.Join("/tmp", "axle-ws-tmp-"+filepath.Base(ws)+".txt")
	defer os.Remove(tmpFile)
	if r, err := exec.Run(context.Background(), ExecRequest{Command: "echo ok > " + tmpFile + " && cd /tmp && pwd"}); err != nil || r.ExitCode != 0 {
		t.Fatalf("expected /tmp write and cd /tmp allowed under default baseline, got res=%+v err=%v", r, err)
	}

	// Red-line hard denies (privilege escalation, catastrophic rm in any flag spelling,
	// .git/config, .axle/agsh.json) must stay Denied even under AllowApprover.
	allowExec, err := NewAgshExec(AgshConfig{
		FileConfig: &fc,
		DefaultCwd: ws,
		Approver:   agsh.AllowApprover{},
	})
	if err != nil {
		t.Fatalf("NewAgshExec allow approver: %v", err)
	}
	defer allowExec.Close()
	for _, hardDenied := range []string{
		"sudo ls",
		"rm -rf /",
		"rm -r -f /",
		"rm --recursive --force /",
		"rm -rf ./",
		"rm -Rf ..",
		"echo bad > .git/config",
		"echo '{}' > .axle/agsh.json",
	} {
		r, err := allowExec.Run(context.Background(), ExecRequest{Command: hardDenied})
		if err != nil || r.ExitCode != 126 {
			t.Fatalf("expected %q hard-denied even with AllowApprover (exit 126), got res=%+v err=%v", hardDenied, r, err)
		}
	}

	// Yellow-line asks (recursive rm on subdir, git reset --hard, git push) fail closed
	// under DenyApprover (headless), and succeed when approved.
	for _, askBlocked := range []string{
		"rm -rf sub",
		"git reset --hard HEAD",
		"git push origin main",
	} {
		r, err := exec.Run(context.Background(), ExecRequest{Command: askBlocked})
		if err != nil || r.ExitCode != 126 {
			t.Fatalf("expected %q blocked by DenyApprover (exit 126), got res=%+v err=%v", askBlocked, r, err)
		}
	}
	if r, err := allowExec.Run(context.Background(), ExecRequest{Command: "rm -rf sub"}); err != nil || r.ExitCode != 0 {
		t.Fatalf("expected rm -rf sub allowed once approved, got res=%+v err=%v", r, err)
	}

	// DescribeAgshMode maps presets cleanly to standard / permissive / bypass / supervised / readonly.
	if got := DescribeAgshMode(agsh.ModeBypass, &fc); got != "standard" {
		t.Fatalf("expected standard baseline -> standard, got %q", got)
	}
	permFC := agsh.FileConfig{Mode: "bypass", Command: agsh.CommandFileConfig{DenyCatastrophicRM: true}}
	if got := DescribeAgshMode(agsh.ModeBypass, &permFC); got != "permissive" {
		t.Fatalf("expected permissive bypass -> permissive, got %q", got)
	}
	bare := agsh.FileConfig{Mode: "bypass"}
	if got := DescribeAgshMode(agsh.ModeBypass, &bare); got != "bypass" {
		t.Fatalf("expected bare bypass -> bypass, got %q", got)
	}
	ro := fc
	ro.Mode = "readonly"
	if got := DescribeAgshMode(agsh.ModeReadOnly, &ro); got != "readonly" {
		t.Fatalf("expected readonly override -> readonly, got %q", got)
	}
	sup := agsh.FileConfig{Mode: "ask"}
	if got := DescribeAgshMode(agsh.ModeAsk, &sup); got != "supervised" {
		t.Fatalf("expected ask -> supervised, got %q", got)
	}
}

func TestLocalFSWithAgshPathGuard(t *testing.T) {
	ws := t.TempDir()
	extRead := t.TempDir()
	if err := os.WriteFile(filepath.Join(extRead, "doc.txt"), []byte("external"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "secret.env"), []byte("SECRET=1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	pg := agsh.NewPathGuard(agsh.PathGuardConfig{
		Root: ws,
		Rules: []agsh.PathRule{
			{Action: agsh.Allow, Op: agsh.FileReadAny, Path: extRead},
			{Action: agsh.Deny, Op: agsh.FileReadAny, Path: "*.env"},
		},
	})
	fs := NewLocalFS(ws).WithPathGuard(pg)

	// Path allowed by agsh PathGuard allow_read is readable through LocalFS.
	data, err := fs.ReadFile(filepath.Join(extRead, "doc.txt"))
	if err != nil || string(data) != "external" {
		t.Fatalf("expected allow_read file readable via LocalFS: data=%q err=%v", data, err)
	}
	// Path denied by agsh PathGuard deny_read is blocked in ReadFile and skipped in Walk.
	if _, err := fs.ReadFile("secret.env"); err == nil {
		t.Fatalf("expected *.env denied via LocalFS")
	}
	var walked []string
	if err := fs.Walk(".", func(p string, isDir bool) error {
		if !isDir {
			walked = append(walked, filepath.Base(p))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range walked {
		if name == "secret.env" {
			t.Fatalf("Walk must skip deny_read file secret.env, got %v", walked)
		}
	}
}

func TestAgshExecBackgroundJobsStatefulAndEphemeral(t *testing.T) {
	ws := t.TempDir()
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")

	// 1. Stateful AgshExec preserves background jobs across Run calls, propagates ApplyMode,
	//    and cleanly terminates leftover jobs and flushes audit log on Close.
	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd:     ws,
		Mode:           agsh.ModeBypass,
		ModeSet:        true,
		Stateful:       true,
		AuditLog:       auditPath,
		DefaultTimeout: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAgshExec stateful: %v", err)
	}

	r1, err := exec.Run(context.Background(), ExecRequest{
		Command: `sh -c 'echo srv-up; sleep 30' > srv.log 2>&1 & SRV=$!`,
	})
	if err != nil || r1.ExitCode != 0 {
		t.Fatalf("start bg failed: res=%+v err=%v", r1, err)
	}
	time.Sleep(250 * time.Millisecond)

	r2, err := exec.Run(context.Background(), ExecRequest{Command: `jobs && cat srv.log`})
	if err != nil || r2.ExitCode != 0 || !strings.Contains(r2.Stdout, "Running") || !strings.Contains(r2.Stdout, "srv-up") {
		t.Fatalf("expected running background job and log output, got res=%+v err=%v", r2, err)
	}

	// ApplyMode dynamically updates the live stateful shell's policy/network posture.
	if err := exec.ApplyMode(permission.ModeReadOnly); err != nil {
		t.Fatalf("ApplyMode(readonly): %v", err)
	}
	if rRO, err := exec.Run(context.Background(), ExecRequest{Command: `echo x > blocked.txt`}); err != nil || rRO.ExitCode != 126 {
		t.Fatalf("expected readonly mode to block writes on live stateful shell, got res=%+v err=%v", rRO, err)
	}

	if err := exec.Close(); err != nil {
		t.Fatalf("stateful Close: %v", err)
	}
	if data, err := os.ReadFile(auditPath); err != nil || len(data) == 0 {
		t.Fatalf("expected non-empty audit log after Close, err=%v len=%d", err, len(data))
	}

	// Verify stateful cwd drift populates ExecResult.Cwd only when diverging from workspace root.
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	cwdExec, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agsh.ModeBypass,
		ModeSet:    true,
		Stateful:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cwdExec.Close()
	if rHome, err := cwdExec.Run(context.Background(), ExecRequest{Command: `pwd`}); err != nil || rHome.Cwd != "" {
		t.Fatalf("expected empty ExecResult.Cwd when at workspace root, got %q err=%v", rHome.Cwd, err)
	}
	if rSub, err := cwdExec.Run(context.Background(), ExecRequest{Command: `cd sub && pwd`}); err != nil || !strings.HasSuffix(rSub.Cwd, "/sub") {
		t.Fatalf("expected ExecResult.Cwd ending in /sub after cd sub, got %q err=%v", rSub.Cwd, err)
	}
	if rBack, err := cwdExec.Run(context.Background(), ExecRequest{Command: `cd ..`}); err != nil || rBack.Cwd != "" {
		t.Fatalf("expected empty ExecResult.Cwd after returning to workspace root, got %q err=%v", rBack.Cwd, err)
	}

	// 2. Non-stateful (ephemeral) AgshExec closes its per-call shell without closing shared auditSink.
	auditPath2 := filepath.Join(t.TempDir(), "audit2.jsonl")
	ephem, err := NewAgshExec(AgshConfig{
		DefaultCwd: ws,
		Mode:       agsh.ModeBypass,
		ModeSet:    true,
		Stateful:   false,
		AuditLog:   auditPath2,
	})
	if err != nil {
		t.Fatalf("NewAgshExec ephemeral: %v", err)
	}
	defer ephem.Close()
	if rA, err := ephem.Run(context.Background(), ExecRequest{Command: `sleep 30 & echo one`}); err != nil || rA.ExitCode != 0 {
		t.Fatalf("ephemeral run 1 failed: res=%+v err=%v", rA, err)
	}
	if rB, err := ephem.Run(context.Background(), ExecRequest{Command: `echo two`}); err != nil || rB.ExitCode != 0 || strings.TrimSpace(rB.Stdout) != "two" {
		t.Fatalf("ephemeral run 2 failed: res=%+v err=%v", rB, err)
	}
}

func TestAgshExecEnvironmentInfoReadOnlyAndArtifactSpillLifecycle(t *testing.T) {
	ws := t.TempDir()
	exec, err := NewAgshExec(AgshConfig{
		DefaultCwd:  ws,
		Mode:        agsh.ModeBypass,
		ModeSet:     true,
		Stateful:    true,
		OutputLimit: 256,
	})
	if err != nil {
		t.Fatalf("NewAgshExec: %v", err)
	}
	artDir := exec.ArtifactDir()
	if artDir == "" {
		t.Fatalf("expected ephemeral ArtifactDir configured by default")
	}

	// ToolDescription and IsReadOnlyCommand expose accurate runtime capabilities.
	desc := exec.ToolDescription()
	for _, want := range []string{"agsh", "POSIX/Bash subset", "virtual job ID", "overflow spills to readable file"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("ToolDescription missing %q:\n%s", want, desc)
		}
	}
	if !exec.IsReadOnlyCommand("ls -la") {
		t.Fatalf("expected ls -la classified read-only")
	}
	if exec.IsReadOnlyCommand("echo x > file.txt") {
		t.Fatalf("expected redirect write NOT classified read-only")
	}

	// Small output triggers zero disk I/O (artifact directory does not exist yet).
	rSmall, err := exec.Run(context.Background(), ExecRequest{Command: "echo hi"})
	if err != nil || rSmall.Truncated || rSmall.ArtifactPath != "" {
		t.Fatalf("small output should not truncate or spill: res=%+v err=%v", rSmall, err)
	}
	if _, statErr := os.Stat(artDir); !os.IsNotExist(statErr) {
		t.Fatalf("artifact dir should be created lazily on overflow, statErr=%v", statErr)
	}

	// Oversized output spills to a readable artifact file accessible through LocalFS + PathGuard.
	rBig, err := exec.Run(context.Background(), ExecRequest{Command: `i=0; while [ $i -lt 40 ]; do echo "line-$i-0123456789abcdef"; i=$((i+1)); done`})
	if err != nil || !rBig.Truncated || rBig.ArtifactPath == "" {
		t.Fatalf("expected oversized output to truncate and spill: res=%+v err=%v", rBig, err)
	}
	localFS := NewLocalFS(ws).WithReadOnlyDirs(artDir).WithPathGuard(exec.PathGuard())
	spilledData, err := localFS.ReadFile(rBig.ArtifactPath)
	if err != nil || !strings.Contains(string(spilledData), "line-20-0123456789abcdef") {
		t.Fatalf("expected spilled artifact readable via LocalFS: err=%v len=%d", err, len(spilledData))
	}

	// Partial stdout is preserved on timeout.
	rTimeout, err := exec.Run(context.Background(), ExecRequest{
		Command: `echo partial-before-timeout; sleep 5`,
		Timeout: 150 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) || !rTimeout.TimedOut {
		t.Fatalf("expected timeout error and flag, got err=%v res=%+v", err, rTimeout)
	}
	if !strings.Contains(rTimeout.Stdout, "partial-before-timeout") {
		t.Fatalf("expected partial stdout preserved on timeout, got %+v", rTimeout)
	}

	// Close cleans up the executor-owned ephemeral artifact directory.
	if err := exec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, statErr := os.Stat(artDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected Close to remove ephemeral artifact dir %s, statErr=%v", artDir, statErr)
	}
}
