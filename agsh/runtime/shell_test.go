package runtime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/agsh/audit"
	"github.com/skoowoo/agsh/builtin"
	"github.com/skoowoo/agsh/output"
	"github.com/skoowoo/agsh/policy"
	"github.com/skoowoo/agsh/sandbox"
)

func newTestShell(t *testing.T, mode policy.Mode, dir string, extra ...func(*Config)) *Shell {
	t.Helper()
	pg := policy.NewPathGuard(policy.PathGuardConfig{Root: dir})
	cfg := Config{
		SessionID: "test",
		Dir:       dir,
		PathGuard: pg,
		Policy: policy.NewEngine(policy.Config{
			Mode:      mode,
			PathGuard: pg,
		}),
	}
	for _, fn := range extra {
		fn(&cfg)
	}
	sh, err := New(cfg)
	if err != nil {
		t.Fatalf("New shell: %v", err)
	}
	t.Cleanup(func() { _ = sh.Close() })
	return sh
}

func TestRuntimeBlocksDynamicBypass(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "keep.txt")
	if err := os.WriteFile(target, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	sh := newTestShell(t, policy.ModeReadOnly, ws)

	bypasses := []struct {
		name   string
		script string
	}{
		{"var_expansion", `CMD=rm; $CMD keep.txt`},
		{"cmd_substitution", `$(echo rm) keep.txt`},
		{"eval_bypass", `eval "rm keep.txt"`},
		{"array_expansion", `A=(rm keep.txt); "${A[@]}"`},
	}

	for _, tc := range bypasses {
		t.Run(tc.name, func(t *testing.T) {
			res := sh.Run(context.Background(), tc.script)
			if !res.Denied || res.ExitCode != 126 {
				t.Fatalf("expected denial (exit 126), got denied=%v exit=%d stdout=%q stderr=%q",
					res.Denied, res.ExitCode, res.Stdout.Text, res.Stderr.Text)
			}
			if _, err := os.Stat(target); err != nil {
				t.Fatalf("target file was deleted despite policy denial: %v", err)
			}
		})
	}
}

func TestRuntimeBlocksRedirectionAndSymlinkEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	// 1. Readonly mode blocks write redirection inside workspace, allows /dev/null.
	ro := newTestShell(t, policy.ModeReadOnly, ws)
	res := ro.Run(context.Background(), `echo hi > blocked.txt`)
	if !res.Denied {
		t.Fatalf("expected write redirect to be denied in readonly mode")
	}
	if _, err := os.Stat(filepath.Join(ws, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("blocked.txt must not be created")
	}

	resNull := ro.Run(context.Background(), `echo hi > /dev/null`)
	if resNull.ExitCode != 0 || resNull.Denied {
		t.Fatalf("/dev/null redirect should succeed in readonly mode, got %+v", resNull)
	}

	// 2. Bypass mode still enforces PathGuard workspace boundary and symlink escape.
	link := filepath.Join(ws, "outlink")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	bp := newTestShell(t, policy.ModeBypass, ws)

	resInside := bp.Run(context.Background(), `echo ok > ok.txt && cat ok.txt`)
	if resInside.ExitCode != 0 || strings.TrimSpace(resInside.Stdout.Text) != "ok" {
		t.Fatalf("write inside root should succeed: %+v", resInside)
	}

	resOutside := bp.Run(context.Background(), `echo bad > "`+filepath.Join(outside, "pwn.txt")+`"`)
	if !resOutside.Denied {
		t.Fatalf("write outside root must be denied even in bypass mode")
	}

	resSymlink := bp.Run(context.Background(), `echo bad > outlink/pwn.txt`)
	if !resSymlink.Denied {
		t.Fatalf("write through escaping symlink must be denied")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("pwn.txt must not exist outside workspace")
	}
}

func TestStatefulSessionAndCDBoundary(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	sh := newTestShell(t, policy.ModeReadOnly, ws)

	r1 := sh.Run(context.Background(), `export GREETING="hello-agsh"; cd sub`)
	if r1.ExitCode != 0 {
		t.Fatalf("r1 failed: %+v", r1)
	}

	r2 := sh.Run(context.Background(), `echo "$GREETING" && pwd`)
	if r2.ExitCode != 0 {
		t.Fatalf("r2 failed: %+v", r2)
	}
	if !strings.Contains(r2.Stdout.Text, "hello-agsh") || !strings.Contains(r2.Stdout.Text, "sub") {
		t.Fatalf("state not preserved across runs: %q", r2.Stdout.Text)
	}

	// Attempt to cd outside workspace root must be denied and preserve cwd.
	r3 := sh.Run(context.Background(), `cd ../..`)
	if !r3.Denied {
		t.Fatalf("cd outside root must be denied")
	}
	if sh.Dir() != sub {
		t.Fatalf("cwd changed after denied cd: got %q, want %q", sh.Dir(), sub)
	}
}

func TestApproverCallback(t *testing.T) {
	ws := t.TempDir()
	var seen []ApprovalRequest

	sh := newTestShell(t, policy.ModeSafe, ws, func(c *Config) {
		c.Approver = ApproverFunc(func(_ context.Context, req ApprovalRequest) (bool, error) {
			seen = append(seen, req)
			return req.Kind == "file" || (len(req.Argv) > 0 && req.Argv[0] == "touch"), nil
		})
	})

	rAllow := sh.Run(context.Background(), `touch created.txt`)
	if rAllow.ExitCode != 0 || rAllow.Denied {
		t.Fatalf("approved touch should succeed: %+v", rAllow)
	}

	rDeny := sh.Run(context.Background(), `rm created.txt`)
	if !rDeny.Denied {
		t.Fatalf("unapproved rm should be denied")
	}
	if len(seen) != 2 {
		t.Fatalf("expected 2 approval requests, got %d", len(seen))
	}
}

func TestBuiltinRegistryExtensionPoint(t *testing.T) {
	ws := t.TempDir()
	reg := builtin.NewRegistry()
	called := false
	reg.Register("faststat", func(_ context.Context, io builtin.IO, args []string) (uint8, error) {
		called = true
		_, _ = io.Stdout.Write([]byte("in-process:" + strings.Join(args, ",") + "\n"))
		return 0, nil
	})

	sh := newTestShell(t, policy.ModeBypass, ws, func(c *Config) {
		c.Builtins = reg
	})

	res := sh.Run(context.Background(), `faststat a b c`)
	if !called || res.ExitCode != 0 || res.Stdout.Text != "in-process:a,b,c\n" {
		t.Fatalf("builtin extension failed: called=%v res=%+v", called, res)
	}
}

func TestNonInteractiveEnvAndTimeout(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, policy.ModeReadOnly, ws, func(c *Config) {
		c.Timeout = 200 * time.Millisecond
		c.KillGrace = 50 * time.Millisecond
	})

	rEnv := sh.Run(context.Background(), `echo "$CI|$NO_COLOR|$GIT_PAGER|$AGSH"`)
	if strings.TrimSpace(rEnv.Stdout.Text) != "1|1|cat|1" {
		t.Fatalf("unexpected non-interactive env: %q", rEnv.Stdout.Text)
	}

	// Verify timeout kills sleeping external process cleanly.
	bp := newTestShell(t, policy.ModeBypass, ws, func(c *Config) {
		c.Timeout = 150 * time.Millisecond
		c.KillGrace = 50 * time.Millisecond
	})
	start := time.Now()
	rTimeout := bp.Run(context.Background(), `sleep 10`)
	elapsed := time.Since(start)
	if !rTimeout.TimedOut || rTimeout.ExitCode != 124 {
		t.Fatalf("expected timeout (124), got timedOut=%v exit=%d err=%v", rTimeout.TimedOut, rTimeout.ExitCode, rTimeout.Err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took too long to kill child: %s", elapsed)
	}
}

func TestOutputBudgetAndAuditEvents(t *testing.T) {
	ws := t.TempDir()
	artDir := filepath.Join(ws, "artifacts")
	var events []audit.Event

	sh := newTestShell(t, policy.ModeReadOnly, ws, func(c *Config) {
		c.Audit = audit.FuncSink(func(e audit.Event) { events = append(events, e) })
		c.Output = output.BudgetConfig{
			HeadBytes:   64,
			TailBytes:   64,
			ArtifactDir: artDir,
			SpillToFile: true,
			Sanitize:    true,
		}
	})

	res := sh.Run(context.Background(), `seq 1 500`)
	if res.ExitCode != 0 {
		t.Fatalf("seq failed: %+v", res)
	}
	if !res.Stdout.Truncated || res.Stdout.ArtifactPath == "" {
		t.Fatalf("expected truncated stdout with artifact, got %+v", res.Stdout)
	}
	if len(events) < 3 {
		t.Fatalf("expected run_start, exec, run_end audit events, got %d", len(events))
	}
}

type recordingSandbox struct {
	profiles []sandbox.Profile
}

func (r *recordingSandbox) Capabilities() sandbox.Capabilities {
	return sandbox.Capabilities{Name: "mock-sandbox", Available: true, Enforcing: true}
}

func (r *recordingSandbox) WrapCommand(_ context.Context, cmd *exec.Cmd, prof sandbox.Profile) (*exec.Cmd, error) {
	r.profiles = append(r.profiles, prof)
	return cmd, nil
}

func TestRuntimeEnvScrubbingAndSandboxProfile(t *testing.T) {
	ws := t.TempDir()
	rec := &recordingSandbox{}
	netLocal := sandbox.NetworkLocalhost
	var execEvents []audit.Event

	sh := newTestShell(t, policy.ModeReadOnly, ws, func(c *Config) {
		c.Sandbox = rec
		c.NetworkMode = &netLocal
		c.ScrubEnv = true
		c.PassEnv = []string{"KEEP_TOKEN"}
		c.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"OPENAI_API_KEY=sk-secret",
			"GITHUB_TOKEN=ghp-secret",
			"KEEP_TOKEN=visible-ok",
		}
		c.Audit = audit.FuncSink(func(e audit.Event) {
			if e.Kind == audit.KindExec {
				execEvents = append(execEvents, e)
			}
		})
	})

	res := sh.Run(context.Background(), `printenv`)
	if res.ExitCode != 0 {
		t.Fatalf("printenv failed: %+v", res)
	}
	if strings.Contains(res.Stdout.Text, "OPENAI_API_KEY") || strings.Contains(res.Stdout.Text, "GITHUB_TOKEN") {
		t.Fatalf("sensitive env vars leaked to child process:\n%s", res.Stdout.Text)
	}
	if !strings.Contains(res.Stdout.Text, "KEEP_TOKEN=visible-ok") {
		t.Fatalf("pass-through env var missing:\n%s", res.Stdout.Text)
	}
	if len(rec.profiles) != 1 {
		t.Fatalf("expected 1 sandbox profile, got %d", len(rec.profiles))
	}
	p := rec.profiles[0]
	if p.AllowWrite || p.Network != sandbox.NetworkLocalhost || !p.ProtectGitHooks || p.WorkspaceRoot != ws {
		t.Fatalf("unexpected sandbox profile: %+v", p)
	}
	if len(execEvents) != 1 || execEvents[0].Sandbox != "mock-sandbox" {
		t.Fatalf("expected audit exec event with sandbox=mock-sandbox, got %+v", execEvents)
	}
}
