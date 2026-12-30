package workspace_test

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
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

type testExecOpts struct {
	cwd            string
	mode           permission.Mode
	fileConfig     *permission.Rules
	approver       runtime.Approver
	outputLimit    int
	artifactDir    string
	auditLog       string
	defaultTimeout time.Duration
}

func newTestAgshExec(t *testing.T, opts testExecOpts) (*workspace.AgshExec, *permission.Engine) {
	t.Helper()
	var fc permission.Rules
	if opts.fileConfig != nil {
		fc = *opts.fileConfig
	}
	if opts.mode != "" {
		fc.Mode = opts.mode
	}
	eng, err := fc.BuildEngine(opts.cwd)
	if err != nil {
		t.Fatalf("BuildEngine: %v", err)
	}
	shCfg, err := testShellConfig(fc, opts.cwd, eng)
	if err != nil {
		t.Fatalf("shell config: %v", err)
	}
	exec, err := workspace.NewAgshExec(workspace.AgshConfig{
		Shell: shCfg,
		BuildHooks: func(aud agsh.AuditSink) agsh.Hooks {
			return permission.NewShellHooks(eng, opts.approver, aud)
		},
		DefaultTimeout: opts.defaultTimeout,
		ShellOptions: workspace.ShellOptions{
			OutputLimit: opts.outputLimit,
			ArtifactDir: opts.artifactDir,
			AuditLog:    opts.auditLog,
		},
	})
	if err != nil {
		t.Fatalf("NewAgshExec: %v", err)
	}
	return exec, eng
}

func testShellConfig(fc permission.Rules, dir string, eng *permission.Engine) (agsh.Config, error) {
	readOnly := eng != nil && eng.IsReadOnly()
	backendName := strings.TrimSpace(fc.Sandbox.Backend)
	if backendName == "" {
		backendName = "auto"
	}
	sb, err := agsh.ResolveSandbox(backendName)
	if err != nil {
		return agsh.Config{}, err
	}
	netMode := agsh.NetworkAll
	if rawNet := strings.TrimSpace(fc.Sandbox.Network); rawNet != "" {
		nm, ok := agsh.ParseNetworkMode(rawNet)
		if !ok {
			return agsh.Config{}, errors.New("invalid sandbox.network")
		}
		netMode = nm
	}
	if readOnly {
		netMode = agsh.NetworkNone
	}
	cfg := agsh.Config{
		Dir:      dir,
		ReadOnly: readOnly,
		Env: agsh.EnvConfig{
			NonInteractive: true,
			DenySensitive:  true,
			Allow:          fc.Env.Allow,
			Deny:           fc.Env.Deny,
		},
		Sandbox: agsh.SandboxConfig{
			Backend:       sb,
			Network:       netMode,
			IsolateWrites: fc.Sandbox.IsolateWrites,
		},
	}
	if eng != nil {
		cfg.PathGuard = eng.PathGuard()
		cfg.Classifier = eng.Classifier()
	}
	return cfg, nil
}

func applyTestMode(t *testing.T, eng *permission.Engine, exec *workspace.AgshExec, mode permission.Mode) {
	t.Helper()
	if err := eng.ApplyMode(mode); err != nil {
		t.Fatalf("ApplyMode(%s): %v", mode, err)
	}
	allowWrite := mode != permission.ModeReadOnly
	exec.SetAllowWrite(allowWrite)
	if allowWrite {
		exec.SetNetworkMode(agsh.NetworkAll)
	} else {
		exec.SetNetworkMode(agsh.NetworkNone)
	}
}

func TestAgshExecReadOnlyBlocksDynamicBypassAndRedirects(t *testing.T) {
	ws := t.TempDir()
	keep := filepath.Join(ws, "keep.txt")
	if err := os.WriteFile(keep, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec, _ := newTestAgshExec(t, testExecOpts{
		cwd:  ws,
		mode: permission.ModeReadOnly,
	})
	defer exec.Close()

	res, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "cat keep.txt"})
	if err != nil || res.ExitCode != 0 || res.Stdout != "ok" {
		t.Fatalf("cat failed: res=%+v err=%v", res, err)
	}

	res, err = exec.Run(context.Background(), workspace.ExecRequest{Command: "CMD=rm; $CMD keep.txt"})
	if err != nil {
		t.Fatalf("policy denial should return exit 126 with nil err, got %v", err)
	}
	if res.ExitCode != 126 || !strings.Contains(res.Stderr, "agsh blocked") {
		t.Fatalf("expected exit 126 block denial, got %+v", res)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("keep.txt should still exist: %v", err)
	}

	res, err = exec.Run(context.Background(), workspace.ExecRequest{Command: "echo pwn > new.txt"})
	if err != nil || res.ExitCode != 126 {
		t.Fatalf("expected write redirect denial, got res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt should not have been created")
	}
}

func TestAgshExecSupervisedApprover(t *testing.T) {
	ws := t.TempDir()
	var asked []string

	exec, _ := newTestAgshExec(t, testExecOpts{
		cwd:  ws,
		mode: permission.ModeSupervised,
		approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
			cmd := permission.ExtractBashCommand(call.Input)
			asked = append(asked, cmd)
			return strings.HasPrefix(cmd, "touch"), nil
		}),
	})
	defer exec.Close()

	res, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "CMD=touch; $CMD ok.txt"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("approved touch failed: res=%+v err=%v", res, err)
	}
	if len(asked) != 1 || asked[0] != "touch ok.txt" {
		t.Fatalf("expected post-expansion approval for 'touch ok.txt', got %v", asked)
	}
}

func TestAgshExecWorkspaceBoundaryAndSanitization(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	fc, _ := permission.Preset(permission.ModePermissive)
	fc.Sandbox.IsolateWrites = true
	exec, _ := newTestAgshExec(t, testExecOpts{
		cwd:         ws,
		fileConfig:  &fc,
		outputLimit: 256,
		artifactDir: filepath.Join(ws, "artifacts"),
	})
	defer exec.Close()

	res, err := exec.Run(context.Background(), workspace.ExecRequest{Command: `printf '\033[32mhello\033[0m\n' > msg.txt && cat msg.txt`})
	if err != nil || res.ExitCode != 0 || res.Stdout != "hello\n" {
		t.Fatalf("expected clean output inside workspace, got res=%+v err=%v", res, err)
	}

	res, err = exec.Run(context.Background(), workspace.ExecRequest{Command: `echo bad > "` + filepath.Join(outside, "escape.txt") + `"`})
	if err != nil || res.ExitCode != 126 {
		t.Fatalf("expected outside write denial, got res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("escape.txt must not be created outside workspace")
	}

	res, err = exec.Run(context.Background(), workspace.ExecRequest{
		Command: "sleep 10",
		Timeout: 150 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got err=%v res=%+v", err, res)
	}
}

func TestAgshExecStatelessIsolation(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	exec, _ := newTestAgshExec(t, testExecOpts{
		cwd:  ws,
		mode: permission.ModePermissive,
	})
	defer exec.Close()

	res1, err := exec.Run(context.Background(), workspace.ExecRequest{Command: `export AX_VAL=42; cd sub && echo "$AX_VAL:$(basename "$PWD")"`})
	if err != nil || res1.ExitCode != 0 || strings.TrimSpace(res1.Stdout) != "42:sub" {
		t.Fatalf("run1 failed: res=%+v err=%v", res1, err)
	}
	if res1.Cwd != "" {
		t.Fatalf("expected empty ExecResult.Cwd in stateless mode, got %q", res1.Cwd)
	}
	res2, err := exec.Run(context.Background(), workspace.ExecRequest{Command: `echo "${AX_VAL:-unset}:$(basename "$PWD")"`})
	if err != nil || res2.ExitCode != 0 || strings.TrimSpace(res2.Stdout) != "unset:"+filepath.Base(ws) {
		t.Fatalf("expected stateless isolation across calls: res=%+v err=%v", res2, err)
	}
}

func TestAgshExecCloseWithAuditLog(t *testing.T) {
	ws := t.TempDir()
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")

	exec, _ := newTestAgshExec(t, testExecOpts{
		cwd:      ws,
		mode:     permission.ModePermissive,
		auditLog: auditPath,
	})
	res, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "echo audited"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("run failed: res=%+v err=%v", res, err)
	}
	if err := exec.Close(); err != nil {
		t.Fatalf("first Close returned error: %v", err)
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
	var calls []runtime.ToolCall

	exec, _ := newTestAgshExec(t, testExecOpts{
		cwd:  ws,
		mode: permission.ModeSupervised,
		approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
			calls = append(calls, call)
			return true, nil
		}),
	})
	defer exec.Close()

	res, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "touch a.txt && touch b.txt"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("batch approved command failed: res=%+v err=%v", res, err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 batch approval, got %d: %+v", len(calls), calls)
	}
	if calls[0].Approval == nil || len(calls[0].Approval.BatchItems) != 2 {
		t.Fatalf("expected 2 typed BatchItems, got %+v", calls[0].Approval)
	}
	for _, f := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(ws, f)); err != nil {
			t.Fatalf("expected %s to exist: %v", f, err)
		}
	}

	ws2 := t.TempDir()
	execDeny, _ := newTestAgshExec(t, testExecOpts{
		cwd:  ws2,
		mode: permission.ModeSupervised,
		approver: runtime.ApproverFunc(func(_ context.Context, _ runtime.ToolCall, _ string) (bool, error) {
			return false, &runtime.UserRejectionError{Reason: "do not split"}
		}),
	})
	defer execDeny.Close()

	resDeny, err := execDeny.Run(context.Background(), workspace.ExecRequest{Command: "touch first.txt && touch second.txt"})
	if err != nil || resDeny.ExitCode != 126 {
		t.Fatalf("expected exit 126 batch denial, got res=%+v err=%v", resDeny, err)
	}
	if !strings.Contains(resDeny.Stderr, "do not split") {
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
	exec, _ := newTestAgshExec(t, testExecOpts{
		cwd:  ws,
		mode: permission.ModePermissive,
	})
	defer exec.Close()

	res, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "echo bad > .git/hooks/pre-commit"})
	if err != nil || res.ExitCode != 126 {
		t.Fatalf("expected .git/hooks write redirect denied, got res=%+v err=%v", res, err)
	}
	res2, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "echo bad > .git/config"})
	if err != nil || res2.ExitCode != 126 {
		t.Fatalf("expected .git/config write redirect denied, got res=%+v err=%v", res2, err)
	}
}

func TestStandardPresetAutonomyAndBoundaries(t *testing.T) {
	ws := t.TempDir()
	fc, _ := permission.Preset(permission.ModeStandard)
	exec, _ := newTestAgshExec(t, testExecOpts{
		fileConfig: &fc,
		cwd:        ws,
		approver:   runtime.DenyApprover(),
	})
	defer exec.Close()

	res, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "mkdir -p sub && echo ok > sub/hello.txt && cat sub/hello.txt && rm sub/hello.txt"})
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "ok" {
		t.Fatalf("expected autonomous workspace write & single-file rm to succeed, got res=%+v err=%v", res, err)
	}
	res2, err := exec.Run(context.Background(), workspace.ExecRequest{Command: `sh -c "echo script-ok"`})
	if err != nil || res2.ExitCode != 0 || strings.TrimSpace(res2.Stdout) != "script-ok" {
		t.Fatalf("expected general sh -c to succeed under 8/10 baseline, got res=%+v err=%v", res2, err)
	}

	if fc.Path.DefaultRead != "" && fc.Path.DefaultRead != "allow" {
		t.Fatalf("expected standard preset default_read=allow, got %q", fc.Path.DefaultRead)
	}
	outsideFile := filepath.Join(string(filepath.Separator), "nonexistent-outside-root", "outside.txt")
	if r, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "echo bad > " + outsideFile}); err != nil || r.ExitCode != 126 {
		t.Fatalf("expected outside write redirect blocked, got res=%+v err=%v", r, err)
	}
	tmpFile := filepath.Join("/tmp", "axle-ws-tmp-"+filepath.Base(ws)+".txt")
	defer os.Remove(tmpFile)
	if r, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "echo ok > " + tmpFile + " && cd /tmp && pwd"}); err != nil || r.ExitCode != 0 {
		t.Fatalf("expected /tmp write and cd /tmp allowed under default baseline, got res=%+v err=%v", r, err)
	}

	allowAll := runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) { return true, nil })
	allowExec, _ := newTestAgshExec(t, testExecOpts{
		fileConfig: &fc,
		cwd:        ws,
		approver:   allowAll,
	})
	defer allowExec.Close()
	for _, hardDenied := range []string{
		"sudo ls",
		"rm -rf /",
		"rm -r -f /",
		"rm --recursive --force /",
		"rm -rf ./",
		"rm -Rf ..",
		"echo bad > .git/config",
		"echo '{}' > .axle/permissions.json",
		"echo '{}' > .axle/policy.json",
	} {
		r, err := allowExec.Run(context.Background(), workspace.ExecRequest{Command: hardDenied})
		if err != nil || r.ExitCode != 126 {
			t.Fatalf("expected %q hard-denied even with allowAll (exit 126), got res=%+v err=%v", hardDenied, r, err)
		}
	}

	for _, askBlocked := range []string{
		"rm -rf sub",
		"git reset --hard HEAD",
		"git push origin main",
	} {
		r, err := exec.Run(context.Background(), workspace.ExecRequest{Command: askBlocked})
		if err != nil || r.ExitCode != 126 {
			t.Fatalf("expected %q blocked by DenyApprover (exit 126), got res=%+v err=%v", askBlocked, r, err)
		}
	}
	if r, err := allowExec.Run(context.Background(), workspace.ExecRequest{Command: "rm -rf sub"}); err != nil || r.ExitCode != 0 {
		t.Fatalf("expected rm -rf sub allowed once approved, got res=%+v err=%v", r, err)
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

	pg := agsh.NewPathGuard(agsh.PathGuardConfig{
		Root: ws,
		Rules: []agsh.BoundaryRule{
			{Deny: false, Op: agsh.FileRead, Path: extRead},
			{Deny: true, Op: agsh.FileRead, Path: "*.env"},
		},
	})
	fs := workspace.NewLocalFS(ws).WithPathGuard(pg)

	data, err := fs.ReadFile(filepath.Join(extRead, "doc.txt"))
	if err != nil || string(data) != "external" {
		t.Fatalf("expected allow_read file readable via LocalFS: data=%q err=%v", data, err)
	}
	if _, err := fs.ReadFile("secret.env"); err == nil {
		t.Fatalf("expected *.env denied via LocalFS")
	}
}

func TestLocalFSAllowsTempWriteAndReadConsistentWithPathGuard(t *testing.T) {
	ws := t.TempDir()
	tmpDir := filepath.Join("/tmp", "axle-localfs-it-"+filepath.Base(ws))
	defer os.RemoveAll(tmpDir)
	target := filepath.Join(tmpDir, "mock.py")

	// 1. Standard preset (AllowTempWrite=true): LocalFS write/read in /tmp succeeds.
	fc, _ := permission.Preset(permission.ModeStandard)
	exec, eng := newTestAgshExec(t, testExecOpts{fileConfig: &fc, cwd: ws})
	defer exec.Close()

	fs := workspace.NewLocalFS(ws).WithPathGuard(eng.PathGuard())
	if err := fs.WriteFile(target, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatalf("expected LocalFS WriteFile to /tmp allowed under standard preset: %v", err)
	}
	got, err := fs.ReadFile(target)
	if err != nil || string(got) != "print('ok')\n" {
		t.Fatalf("expected LocalFS ReadFile from /tmp allowed under standard preset: data=%q err=%v", got, err)
	}

	// 2. Switching live to ModeReadOnly disables temp writes in LocalFS while keeping non-sensitive reads aligned with DefaultRead=allow.
	applyTestMode(t, eng, exec, permission.ModeReadOnly)
	if err := fs.WriteFile(target, []byte("nope"), 0o644); err == nil {
		t.Fatalf("expected LocalFS WriteFile to /tmp denied after SetMode(readonly)")
	}
	if _, err := fs.ReadFile(target); err != nil {
		t.Fatalf("expected non-sensitive ReadFile from /tmp allowed under DefaultRead=allow even in readonly mode, got %v", err)
	}

	// 3. IsolateWrites=true blocks /tmp writes in LocalFS even under standard mode,
	//    and DefaultRead=deny blocks /tmp reads too.
	fcNoTmp, _ := permission.Preset(permission.ModeStandard)
	fcNoTmp.Sandbox.IsolateWrites = true
	fcNoTmp.Path.DefaultRead = "deny"
	execNoTmp, engNoTmp := newTestAgshExec(t, testExecOpts{fileConfig: &fcNoTmp, cwd: ws})
	defer execNoTmp.Close()
	fsNoTmp := workspace.NewLocalFS(ws).WithPathGuard(engNoTmp.PathGuard())
	if err := fsNoTmp.WriteFile(target, []byte("nope"), 0o644); err == nil {
		t.Fatalf("expected LocalFS WriteFile to /tmp denied when IsolateWrites=true")
	}
	if _, err := fsNoTmp.ReadFile(target); err == nil {
		t.Fatalf("expected LocalFS ReadFile from /tmp denied when IsolateWrites=true and DefaultRead=deny")
	}
}

func TestLocalFSDelegatesReadAccessToPathGuard(t *testing.T) {
	ws := t.TempDir()
	ext := t.TempDir()
	extFile := filepath.Join(ext, "note.txt")
	if err := os.WriteFile(extFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Without a PathGuard, standalone LocalFS confines reads to workspace roots.
	fsNoGuard := workspace.NewLocalFS(ws)
	if _, err := fsNoGuard.ReadFile(extFile); err == nil {
		t.Fatalf("expected standalone LocalFS without PathGuard to fail closed outside workspace")
	}

	// With PathGuard(DefaultRead=ReadDeny), reads remain confined to workspace roots.
	pgStrict := agsh.NewPathGuard(agsh.PathGuardConfig{Root: ws, DefaultRead: agsh.ReadDeny})
	fsStrict := workspace.NewLocalFS(ws).WithPathGuard(pgStrict)
	if _, err := fsStrict.ReadFile(extFile); err == nil {
		t.Fatalf("expected LocalFS to honor PathGuard.DefaultRead=ReadDeny")
	}

	// With PathGuard(DefaultRead=ReadAllow), non-denied reads succeed identically to bash.
	pgBroad := agsh.NewPathGuard(agsh.PathGuardConfig{Root: ws, DefaultRead: agsh.ReadAllow})
	fsBroad := workspace.NewLocalFS(ws).WithPathGuard(pgBroad)
	if b, err := fsBroad.ReadFile(extFile); err != nil || string(b) != "hello" {
		t.Fatalf("expected LocalFS to allow non-denied external read with PathGuard(DefaultRead=ReadAllow): data=%q err=%v", b, err)
	}
}

func TestAgshExecBackgroundJobsAndApplyMode(t *testing.T) {
	ws := t.TempDir()
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")

	exec, eng := newTestAgshExec(t, testExecOpts{
		cwd:            ws,
		mode:           permission.ModePermissive,
		auditLog:       auditPath,
		defaultTimeout: 200 * time.Millisecond,
	})

	r1, err := exec.Run(context.Background(), workspace.ExecRequest{
		Command: `sh -c 'echo srv-up; sleep 30' > srv.log 2>&1 &`,
	})
	if err != nil || r1.ExitCode != 0 {
		t.Fatalf("start bg failed: res=%+v err=%v", r1, err)
	}
	if len(r1.BackgroundJobs) != 1 || r1.BackgroundJobs[0].PID <= 0 {
		t.Fatalf("expected 1 OS background job with real PID, got %+v", r1.BackgroundJobs)
	}
	time.Sleep(250 * time.Millisecond)

	r2, err := exec.Run(context.Background(), workspace.ExecRequest{Command: `jobs && cat srv.log`})
	if err != nil || r2.ExitCode != 0 || !strings.Contains(r2.Stdout, "Running") || !strings.Contains(r2.Stdout, "srv-up") {
		t.Fatalf("expected running background job and log output, got res=%+v err=%v", r2, err)
	}

	applyTestMode(t, eng, exec, permission.ModeReadOnly)
	if rRO, err := exec.Run(context.Background(), workspace.ExecRequest{Command: `echo x > blocked.txt`}); err != nil || rRO.ExitCode != 126 {
		t.Fatalf("expected readonly mode to block writes on live shell, got res=%+v err=%v", rRO, err)
	}

	if err := exec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if data, err := os.ReadFile(auditPath); err != nil || len(data) == 0 {
		t.Fatalf("expected non-empty audit log after Close, err=%v len=%d", err, len(data))
	}

	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	auditPath2 := filepath.Join(t.TempDir(), "audit2.jsonl")
	overrideExec, _ := newTestAgshExec(t, testExecOpts{
		cwd:      ws,
		mode:     permission.ModePermissive,
		auditLog: auditPath2,
	})
	defer overrideExec.Close()
	if rA, err := overrideExec.Run(context.Background(), workspace.ExecRequest{Command: `pwd`, Cwd: sub}); err != nil || rA.ExitCode != 0 || !strings.HasSuffix(strings.TrimSpace(rA.Stdout), "/sub") {
		t.Fatalf("override run 1 failed: res=%+v err=%v", rA, err)
	}
	if rB, err := overrideExec.Run(context.Background(), workspace.ExecRequest{Command: `echo two`}); err != nil || rB.ExitCode != 0 || strings.TrimSpace(rB.Stdout) != "two" {
		t.Fatalf("run 2 after override failed: res=%+v err=%v", rB, err)
	}
}

func TestAgshExecEnvironmentInfoReadOnlyAndArtifactSpillLifecycle(t *testing.T) {
	ws := t.TempDir()
	exec, eng := newTestAgshExec(t, testExecOpts{
		cwd:         ws,
		mode:        permission.ModePermissive,
		outputLimit: 256,
	})
	artDir := exec.ArtifactDir()
	if artDir == "" {
		t.Fatalf("expected ephemeral ArtifactDir configured by default")
	}

	if desc := exec.ToolDescription(); desc != "Execute a shell command in the workspace." {
		t.Fatalf("unexpected ToolDescription: %q", desc)
	}
	applyTestMode(t, eng, exec, permission.ModeReadOnly)
	if descRO := exec.ToolDescription(); !strings.Contains(descRO, "read-only") {
		t.Fatalf("expected read-only in ToolDescription, got %q", descRO)
	}
	applyTestMode(t, eng, exec, permission.ModePermissive)
	if !exec.IsReadOnlyCommand("ls -la") {
		t.Fatalf("expected ls -la classified read-only")
	}
	if exec.IsReadOnlyCommand("echo x > file.txt") {
		t.Fatalf("expected redirect write NOT classified read-only")
	}

	rSmall, err := exec.Run(context.Background(), workspace.ExecRequest{Command: "echo hi"})
	if err != nil || rSmall.Truncated || rSmall.ArtifactPath != "" {
		t.Fatalf("small output should not truncate or spill: res=%+v err=%v", rSmall, err)
	}
	if _, statErr := os.Stat(artDir); !os.IsNotExist(statErr) {
		t.Fatalf("artifact dir should be created lazily on overflow, statErr=%v", statErr)
	}

	rBig, err := exec.Run(context.Background(), workspace.ExecRequest{Command: `i=0; while [ $i -lt 40 ]; do echo "line-$i-0123456789abcdef"; i=$((i+1)); done`})
	if err != nil || !rBig.Truncated || rBig.ArtifactPath == "" {
		t.Fatalf("expected oversized output to truncate and spill: res=%+v err=%v", rBig, err)
	}
	localFS := workspace.NewLocalFS(ws).WithReadOnlyDirs(artDir).WithPathGuard(exec.PathGuard())
	spilledData, err := localFS.ReadFile(rBig.ArtifactPath)
	if err != nil || !strings.Contains(string(spilledData), "line-20-0123456789abcdef") {
		t.Fatalf("expected spilled artifact readable via LocalFS: err=%v len=%d", err, len(spilledData))
	}

	rTimeout, err := exec.Run(context.Background(), workspace.ExecRequest{
		Command: `echo partial-before-timeout; sleep 5`,
		Timeout: 150 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) || !rTimeout.TimedOut {
		t.Fatalf("expected timeout error and flag, got err=%v res=%+v", err, rTimeout)
	}
	if !strings.Contains(rTimeout.Stdout, "partial-before-timeout") {
		t.Fatalf("expected partial stdout preserved on timeout, got %+v", rTimeout)
	}

	if err := exec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, statErr := os.Stat(artDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected Close to remove ephemeral artifact dir %s, statErr=%v", artDir, statErr)
	}
}
