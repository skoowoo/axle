package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/agsh/audit"
	"github.com/skoowoo/axle/agsh/builtin"
	"github.com/skoowoo/axle/agsh/guard"
	"github.com/skoowoo/axle/agsh/output"
	"github.com/skoowoo/axle/agsh/sandbox"
)

func newTestShell(t *testing.T, readOnly bool, dir string, extra ...func(*Config)) *Shell {
	t.Helper()
	pg := guard.NewPathGuard(guard.PathGuardConfig{Root: dir})
	cfg := Config{
		SessionID: "test",
		Dir:       dir,
		PathGuard: pg,
		ReadOnly:  readOnly,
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

	sh := newTestShell(t, true, ws)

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
				t.Fatalf("target file was deleted despite block: %v", err)
			}
		})
	}
}

func TestRuntimeBlocksRedirectionAndSymlinkEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	ro := newTestShell(t, true, ws)
	res := ro.Run(context.Background(), `echo hi > blocked.txt`)
	if !res.Denied {
		t.Fatalf("expected write redirect to be denied in readonly shell")
	}
	if _, err := os.Stat(filepath.Join(ws, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("blocked.txt must not be created")
	}

	resNull := ro.Run(context.Background(), `echo hi > /dev/null`)
	if resNull.ExitCode != 0 || resNull.Denied {
		t.Fatalf("/dev/null redirect should succeed in readonly shell, got %+v", resNull)
	}

	link := filepath.Join(ws, "outlink")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	rw := newTestShell(t, false, ws)

	resInside := rw.Run(context.Background(), `echo ok > ok.txt && cat ok.txt`)
	if resInside.ExitCode != 0 || strings.TrimSpace(resInside.Stdout.Text) != "ok" {
		t.Fatalf("write inside root should succeed: %+v", resInside)
	}

	resOutside := rw.Run(context.Background(), `echo bad > "`+filepath.Join(outside, "pwn.txt")+`"`)
	if !resOutside.Denied {
		t.Fatalf("write outside root must be denied")
	}

	resSymlink := rw.Run(context.Background(), `echo bad > outlink/pwn.txt`)
	if !resSymlink.Denied {
		t.Fatalf("write through escaping symlink must be denied")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("pwn.txt must not exist outside workspace")
	}
}

func TestStatelessSessionAndCDBoundary(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	sh := newTestShell(t, true, ws, func(c *Config) {
		c.PathGuard = guard.NewPathGuard(guard.PathGuardConfig{
			Root:        ws,
			DefaultRead: guard.ReadDeny,
		})
	})

	r1 := sh.Run(context.Background(), `export GREETING="hello-agsh"; cd sub && echo "$GREETING:$(basename "$PWD")"`)
	if r1.ExitCode != 0 || strings.TrimSpace(r1.Stdout.Text) != "hello-agsh:sub" {
		t.Fatalf("r1 failed: %+v", r1)
	}

	r2 := sh.Run(context.Background(), `echo "${GREETING:-unset}:$(basename "$PWD")"`)
	if r2.ExitCode != 0 || strings.TrimSpace(r2.Stdout.Text) != "unset:"+filepath.Base(ws) {
		t.Fatalf("expected fresh stateless Run at root, got %+v", r2)
	}
	if sh.Dir() != ws {
		t.Fatalf("Shell.Dir() should remain anchored at root %q, got %q", ws, sh.Dir())
	}

	r3 := sh.Run(context.Background(), `cd ../..`)
	if !r3.Denied {
		t.Fatalf("cd outside root under DefaultRead=ReadDeny must be denied")
	}
}

func TestBinaryHooksAndCustomErrorPropagation(t *testing.T) {
	ws := t.TempDir()
	sentinelErr := errors.New("custom-host-suspend")
	var seen []ExecEvent

	sh := newTestShell(t, false, ws, func(c *Config) {
		c.Hooks.BeforeExec = func(_ context.Context, ev ExecEvent) error {
			seen = append(seen, ev)
			if len(ev.Argv) > 0 && ev.Argv[0] == "rm" {
				return sentinelErr
			}
			return nil
		}
	})

	rAllow := sh.Run(context.Background(), `touch created.txt`)
	if rAllow.ExitCode != 0 || rAllow.Denied {
		t.Fatalf("allowed touch should succeed: %+v", rAllow)
	}

	rBlock := sh.Run(context.Background(), `rm -rf created.txt`)
	if !rBlock.Denied || rBlock.ExitCode != 126 {
		t.Fatalf("expected rm blocked, got %+v", rBlock)
	}
	if !errors.Is(rBlock.Err, sentinelErr) {
		t.Fatalf("expected BlockError to preserve custom host error via errors.Is, got %v", rBlock.Err)
	}
	if len(seen) != 2 || seen[1].Category != guard.CategoryDestructive {
		t.Fatalf("unexpected ExecEvent sequence: %+v", seen)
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

	sh := newTestShell(t, false, ws, func(c *Config) {
		c.Builtins = reg
	})

	res := sh.Run(context.Background(), `faststat a b c`)
	if !called || res.ExitCode != 0 || res.Stdout.Text != "in-process:a,b,c\n" {
		t.Fatalf("builtin extension failed: called=%v res=%+v", called, res)
	}
}

func TestNonInteractiveEnvAndTimeout(t *testing.T) {
	ws := t.TempDir()

	shDefault := newTestShell(t, true, ws, func(c *Config) {
		c.Env.Base = []string{"PATH=" + os.Getenv("PATH"), "TERM=xterm-256color"}
	})
	rDef := shDefault.Run(context.Background(), `echo "$CI|$TERM|$GIT_PAGER"`)
	if strings.TrimSpace(rDef.Stdout.Text) != "|xterm-256color|" {
		t.Fatalf("default config must not inject/override env: %q", rDef.Stdout.Text)
	}

	sh := newTestShell(t, true, ws, func(c *Config) {
		c.Env = EnvConfig{
			Base:           []string{"PATH=" + os.Getenv("PATH"), "TERM=xterm-256color"},
			Set:            map[string]string{"MY_APP": "agsh-test"},
			NonInteractive: true,
		}
		c.Timeout = 200 * time.Millisecond
	})

	rEnv := sh.Run(context.Background(), `echo "$CI|$NO_COLOR|$GIT_PAGER|$TERM|$MY_APP"`)
	if strings.TrimSpace(rEnv.Stdout.Text) != "|1|cat|xterm-256color|agsh-test" {
		t.Fatalf("unexpected non-interactive env: %q", rEnv.Stdout.Text)
	}

	rw := newTestShell(t, false, ws, func(c *Config) {
		c.Timeout = 150 * time.Millisecond
	})
	start := time.Now()
	rTimeout := rw.Run(context.Background(), `sleep 10`)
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

	sh := newTestShell(t, true, ws, func(c *Config) {
		c.Audit = audit.FuncSink(func(e audit.Event) { events = append(events, e) })
		c.Output = output.BudgetConfig{
			MaxBytes:    128,
			ArtifactDir: artDir,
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
	var execEvents []audit.Event

	sh := newTestShell(t, true, ws, func(c *Config) {
		c.PathGuard.DenyWrite(".git/hooks", ".git/config")
		c.Env = EnvConfig{
			Base: []string{
				"PATH=" + os.Getenv("PATH"),
				"OPENAI_API_KEY=sk-secret",
				"GITHUB_TOKEN=ghp-secret",
				"CORP_INTERNAL_ID=internal-secret",
				"CORP_PUBLIC=ok-public",
				"KEEP_TOKEN=visible-ok",
			},
			DenySensitive: true,
			Allow:         []string{"KEEP_TOKEN", "CORP_PUBLIC"},
			Deny:          []string{"CORP_*"},
		}
		c.Sandbox = SandboxConfig{
			Backend: rec,
			Network: sandbox.NetworkNone,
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
	if strings.Contains(res.Stdout.Text, "OPENAI_API_KEY") || strings.Contains(res.Stdout.Text, "GITHUB_TOKEN") || strings.Contains(res.Stdout.Text, "CORP_INTERNAL_ID") {
		t.Fatalf("sensitive/denied env vars leaked to child process:\n%s", res.Stdout.Text)
	}
	if !strings.Contains(res.Stdout.Text, "KEEP_TOKEN=visible-ok") || !strings.Contains(res.Stdout.Text, "CORP_PUBLIC=ok-public") {
		t.Fatalf("allowed env vars missing:\n%s", res.Stdout.Text)
	}
	if len(rec.profiles) != 1 {
		t.Fatalf("expected 1 sandbox profile, got %d", len(rec.profiles))
	}
	p := rec.profiles[0]
	if p.AllowWrite || p.Network != sandbox.NetworkNone || len(p.DeniedWritePaths) != 2 || p.WorkspaceRoot != ws {
		t.Fatalf("unexpected sandbox profile: %+v", p)
	}
	if len(execEvents) != 1 || execEvents[0].Sandbox != "mock-sandbox" {
		t.Fatalf("expected audit exec event with sandbox=mock-sandbox, got %+v", execEvents)
	}

	// Dynamic SetAllowWrite updates OS sandbox AllowWrite live.
	sh.SetAllowWrite(true)
	_ = sh.Run(context.Background(), `printenv`)
	if len(rec.profiles) != 2 || !rec.profiles[1].AllowWrite {
		t.Fatalf("expected SetAllowWrite(true) to enable sandbox AllowWrite, got %+v", rec.profiles)
	}
}

func TestEnvIngressScrubbingAndExplicitSetInjection(t *testing.T) {
	ws := t.TempDir()
	sh := newTestShell(t, true, ws, func(c *Config) {
		c.Env = EnvConfig{
			Base: []string{
				"PATH=" + os.Getenv("PATH"),
				"OPENAI_API_KEY=host-leaked-secret",
				"AWS_SECRET_ACCESS_KEY=aws-secret",
				"CORP_DENIED=nope",
			},
			Set: map[string]string{
				"WEREAD_API_KEY": "explicit-app-token",
			},
			DenySensitive: true,
			Deny:          []string{"CORP_*"},
		}
	})

	resBuiltin := sh.Run(context.Background(), `echo "openai=$OPENAI_API_KEY aws=$AWS_SECRET_ACCESS_KEY corp=$CORP_DENIED app=$WEREAD_API_KEY"`)
	if resBuiltin.ExitCode != 0 {
		t.Fatalf("echo failed: %+v", resBuiltin)
	}
	wantBuiltin := "openai= aws= corp= app=explicit-app-token\n"
	if resBuiltin.Stdout.Text != wantBuiltin {
		t.Fatalf("builtin env = %q, want %q", resBuiltin.Stdout.Text, wantBuiltin)
	}

	resExt := sh.Run(context.Background(), `printenv`)
	if resExt.ExitCode != 0 {
		t.Fatalf("printenv failed: %+v", resExt)
	}
	if strings.Contains(resExt.Stdout.Text, "host-leaked-secret") || strings.Contains(resExt.Stdout.Text, "aws-secret") || strings.Contains(resExt.Stdout.Text, "CORP_DENIED") {
		t.Fatalf("inherited secrets leaked to child process:\n%s", resExt.Stdout.Text)
	}
	if !strings.Contains(resExt.Stdout.Text, "WEREAD_API_KEY=explicit-app-token") {
		t.Fatalf("explicitly injected Env.Set missing in child process:\n%s", resExt.Stdout.Text)
	}
}
