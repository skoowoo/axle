package agsh_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agsh"
)

func TestSingleImportIntegration(t *testing.T) {
	ws := t.TempDir()

	// 1. Custom classifier + PathGuard + Engine + dynamic allow/deny.
	cls := agsh.DefaultClassifier().Clone()
	cls.Set("myinfo", agsh.CategoryReadOnly)

	eng := agsh.NewEngine(agsh.PolicyConfig{
		Mode:       agsh.ModeAsk,
		Classifier: cls,
		PathGuard: agsh.NewPathGuard(agsh.PathGuardConfig{
			Root:        ws,
			DeniedPaths: agsh.DefaultSensitivePaths(),
		}),
	}).Deny("rm -rf *")

	// 2. Approver that remembers approved session scopes via eng.Allow(...).
	var approvals int
	approver := agsh.ApproverFunc(func(_ context.Context, req agsh.ApprovalRequest) (bool, error) {
		approvals++
		if req.Kind == "command" && len(req.Argv) > 0 && req.Argv[0] == "touch" {
			if req.Decision.Scope != "" {
				eng.Allow(req.Decision.Scope)
			}
			return true, nil
		}
		return false, nil
	})

	// 3. Builtin + Audit + Live streaming + Output budget.
	reg := agsh.NewBuiltinRegistry()
	reg.Register("myinfo", func(_ context.Context, io agsh.BuiltinIO, _ []string) (uint8, error) {
		fmt.Fprintln(io.Stdout, "ok-from-builtin")
		return 0, nil
	})

	var audited int
	var live bytes.Buffer
	sb, err := agsh.ResolveSandbox("off")
	if err != nil {
		t.Fatal(err)
	}

	sh, err := agsh.New(agsh.Config{
		SessionID: "dx-test",
		Dir:       ws,
		Policy:    eng,
		Approver:  approver,
		Sandbox: agsh.SandboxConfig{
			Backend: sb,
			Network: agsh.NetworkAll,
		},
		Builtins: reg,
		Audit: agsh.AuditFunc(func(_ agsh.AuditEvent) {
			audited++
		}),
		Output: agsh.OutputConfig{
			MaxBytes:    256,
			ArtifactDir: filepath.Join(ws, "artifacts"),
			Sanitize:    true,
		},
		StreamStdout: &live,
	})
	if err != nil {
		t.Fatalf("agsh.New: %v", err)
	}
	defer sh.Close()

	// Static explain reflects custom classifier & deny rules.
	exp := sh.Explain("myinfo && rm -rf tmp")
	if exp.Overall != agsh.Deny {
		t.Fatalf("expected explain Deny, got %s", exp.Overall)
	}

	// Custom readonly builtin runs directly and mirrors to live stdout.
	r1 := sh.Run(context.Background(), "myinfo")
	if r1.ExitCode != 0 || strings.TrimSpace(r1.Stdout.Text) != "ok-from-builtin" {
		t.Fatalf("builtin failed: %+v", r1)
	}
	if !strings.Contains(live.String(), "ok-from-builtin") {
		t.Fatalf("expected live stream to contain output, got %q", live.String())
	}

	// First `touch` asks Approver once and caches scope; second `touch` runs without asking again.
	r2 := sh.Run(context.Background(), "touch a.txt")
	r3 := sh.Run(context.Background(), "touch b.txt")
	if r2.ExitCode != 0 || r3.ExitCode != 0 {
		t.Fatalf("touch runs failed: r2=%+v r3=%+v", r2, r3)
	}
	if approvals != 1 {
		t.Fatalf("expected 1 approval (second cached via eng.Allow), got %d", approvals)
	}
	if audited == 0 {
		t.Fatalf("expected audit events to be recorded")
	}
}

func TestSDKLoadConfigFile(t *testing.T) {
	ws := t.TempDir()
	raw := []byte(`{
		"mode": "ask",
		"command": { "allow": ["touch"], "deny_categories": ["destructive"] },
		"path": { "root": ".", "deny_write": [".git/hooks"] },
		"env": { "non_interactive": true, "deny_sensitive": true, "deny": ["CORP_*"], "allow": ["CORP_OK"], "set": { "APP_ENV": "test" } },
		"sandbox": { "backend": "off" },
		"output": { "max_bytes": 1024, "sanitize": true }
	}`)

	fc, err := agsh.ParseConfig(raw)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg, eng, err := fc.BuildConfig(ws, "")
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	// SDK callers can further customize the loaded engine dynamically.
	eng.Allow("mkdir")

	sh, err := agsh.New(cfg)
	if err != nil {
		t.Fatalf("agsh.New: %v", err)
	}
	defer sh.Close()

	res := sh.Run(context.Background(), `mkdir sub && echo "$APP_ENV|$GIT_PAGER"`)
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout.Text) != "test|cat" {
		t.Fatalf("unexpected run result: %+v", res)
	}
}

func TestFileConfigTmpWriteAndCDAlignment(t *testing.T) {
	ws := t.TempDir()
	tmpFile := filepath.Join("/tmp", "agsh-tmp-align-"+filepath.Base(ws)+".txt")
	defer os.Remove(tmpFile)

	// 1. Default bypass (DenyTempWrite: false) allows shell redirection to /tmp and cd /tmp.
	fc := agsh.FileConfig{
		Mode:    "bypass",
		Path:    agsh.PathFileConfig{Root: "."},
		Sandbox: agsh.SandboxFileConfig{Backend: "off"},
	}
	cfg, _, err := fc.BuildConfig(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	sh, err := agsh.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()

	res := sh.Run(context.Background(), "echo ok > "+tmpFile+" && cd /tmp && pwd")
	if res.ExitCode != 0 || res.Denied {
		t.Fatalf("expected /tmp write and cd /tmp allowed when DenyTempWrite=false, got exit=%d denied=%v stderr=%q", res.ExitCode, res.Denied, res.Stderr.Text)
	}

	// 2. DenyTempWrite: true (e.g. sub-agent) blocks both /tmp writes and cd /tmp.
	fc.Sandbox.DenyTempWrite = true
	cfgDenied, _, err := fc.BuildConfig(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	shDenied, err := agsh.New(cfgDenied)
	if err != nil {
		t.Fatal(err)
	}
	defer shDenied.Close()

	resDenyWrite := shDenied.Run(context.Background(), "echo no > "+tmpFile)
	if !resDenyWrite.Denied {
		t.Fatalf("expected /tmp write denied when DenyTempWrite=true, got %+v", resDenyWrite)
	}
	resDenyCD := shDenied.Run(context.Background(), "cd /tmp")
	if !resDenyCD.Denied {
		t.Fatalf("expected cd /tmp denied when DenyTempWrite=true, got %+v", resDenyCD)
	}

	// 3. ModeReadOnly never allows writing /tmp.
	fcRO := agsh.FileConfig{
		Mode:    "readonly",
		Path:    agsh.PathFileConfig{Root: "."},
		Sandbox: agsh.SandboxFileConfig{Backend: "off"},
	}
	cfgRO, _, err := fcRO.BuildConfig(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	shRO, err := agsh.New(cfgRO)
	if err != nil {
		t.Fatal(err)
	}
	defer shRO.Close()

	resRO := shRO.Run(context.Background(), "echo no > "+tmpFile)
	if !resRO.Denied {
		t.Fatalf("expected /tmp write denied in readonly mode, got %+v", resRO)
	}
}

func TestSDKNeverAutoLoadsDiskConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".config", "agsh")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Plant a CLI config in ~/.config/agsh/config.json that sets env and allows touch.
	cliCfg := `{"mode":"bypass","command":{"allow":["touch"]},"env":{"set":{"FROM_CLI_DISK_CFG":"leaked"}}}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cliCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	sh, err := agsh.New(agsh.Config{Dir: ws})
	if err != nil {
		t.Fatalf("agsh.New: %v", err)
	}
	defer sh.Close()

	// SDK must NOT load ~/.config/agsh/config.json: env var is unset and default ModeAsk denies touch.
	rEnv := sh.Run(context.Background(), `echo "v=$FROM_CLI_DISK_CFG"`)
	if rEnv.ExitCode != 0 || strings.TrimSpace(rEnv.Stdout.Text) != "v=" {
		t.Fatalf("SDK leaked env from ~/.config/agsh/config.json: %+v", rEnv)
	}
	rTouch := sh.Run(context.Background(), `touch should-be-denied.txt`)
	if !rTouch.Denied {
		t.Fatalf("SDK loaded bypass/allow rule from ~/.config/agsh/config.json: %+v", rTouch)
	}
}
