package agsh_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agsh"
)

func TestSingleImportIntegration(t *testing.T) {
	ws := t.TempDir()

	cls := agsh.DefaultClassifier().Clone()
	cls.Set("myinfo", agsh.CategoryReadOnly)

	pg := agsh.NewPathGuard(agsh.PathGuardConfig{
		Root:        ws,
		DeniedPaths: agsh.DefaultSensitivePaths(),
	})

	// Host owns all business policy via BeforeExec hook (returning nil or error).
	var blocked int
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
		SessionID:  "dx-test",
		Dir:        ws,
		PathGuard:  pg,
		Classifier: cls,
		Hooks: agsh.Hooks{
			BeforeExec: func(_ context.Context, ev agsh.ExecEvent) error {
				if ev.Category == agsh.CategoryDestructive {
					blocked++
					return errors.New("destructive command denied by host")
				}
				return nil
			},
		},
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

	ins := sh.Inspect("myinfo && rm -rf tmp")
	if len(ins.Commands) != 2 || ins.Commands[0].Category != agsh.CategoryReadOnly || ins.Commands[1].Category != agsh.CategoryDestructive {
		t.Fatalf("unexpected inspection: %+v", ins)
	}

	r1 := sh.Run(context.Background(), "myinfo")
	if r1.ExitCode != 0 || strings.TrimSpace(r1.Stdout.Text) != "ok-from-builtin" {
		t.Fatalf("builtin failed: %+v", r1)
	}
	if !strings.Contains(live.String(), "ok-from-builtin") {
		t.Fatalf("expected live stream to contain output, got %q", live.String())
	}

	r2 := sh.Run(context.Background(), "rm -rf tmp")
	if !r2.Denied || r2.ExitCode != 126 || blocked != 1 {
		t.Fatalf("expected destructive command blocked: res=%+v blocked=%d", r2, blocked)
	}
	if audited == 0 {
		t.Fatalf("expected audit events to be recorded")
	}
}

func TestSDKLoadConfigFile(t *testing.T) {
	ws := t.TempDir()
	raw := []byte(`{
		"path": { "root": ".", "deny_write": [".git/hooks"] },
		"env": { "non_interactive": true, "deny_sensitive": true, "deny": ["CORP_*"], "allow": ["CORP_OK"], "set": { "APP_ENV": "test" } },
		"sandbox": { "backend": "off" },
		"output": { "max_bytes": 1024, "sanitize": true }
	}`)

	fc, err := agsh.ParseConfig(raw)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg, err := fc.BuildConfig(ws, false)
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}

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

	// 1. Default writable (IsolateWrites: false) with DefaultRead=deny allows /tmp write and cd /tmp.
	fc := agsh.FileConfig{
		Path:    agsh.PathFileConfig{Root: ".", DefaultRead: "deny"},
		Sandbox: agsh.SandboxFileConfig{Backend: "off"},
	}
	cfg, err := fc.BuildConfig(ws, false)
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
		t.Fatalf("expected /tmp write and cd /tmp allowed when IsolateWrites=false, got exit=%d denied=%v stderr=%q", res.ExitCode, res.Denied, res.Stderr.Text)
	}

	// Dynamic SetAllowWrite(false) immediately blocks /tmp writes and cd /tmp under DefaultRead=deny!
	sh.SetAllowWrite(false)
	if r := sh.Run(context.Background(), "echo no > "+tmpFile); !r.Denied {
		t.Fatalf("expected /tmp write denied after SetAllowWrite(false), got %+v", r)
	}
	if r := sh.Run(context.Background(), "cd /tmp"); !r.Denied {
		t.Fatalf("expected cd /tmp denied after SetAllowWrite(false), got %+v", r)
	}

	// 2. IsolateWrites: true blocks /tmp writes and cd /tmp under DefaultRead=deny even when writable.
	fc.Sandbox.IsolateWrites = true
	cfgDenied, err := fc.BuildConfig(ws, false)
	if err != nil {
		t.Fatal(err)
	}
	shDenied, err := agsh.New(cfgDenied)
	if err != nil {
		t.Fatal(err)
	}
	defer shDenied.Close()

	if r := shDenied.Run(context.Background(), "echo no > "+tmpFile); !r.Denied {
		t.Fatalf("expected /tmp write denied when IsolateWrites=true, got %+v", r)
	}
	if r := shDenied.Run(context.Background(), "cd /tmp"); !r.Denied {
		t.Fatalf("expected cd /tmp denied when IsolateWrites=true, got %+v", r)
	}

	// 3. Under DefaultRead=allow, cd to non-sensitive outside dirs is aligned with read access,
	//    while writes outside workspace remain denied.
	fcOpen := agsh.FileConfig{
		Path:    agsh.PathFileConfig{Root: ".", DefaultRead: "allow"},
		Sandbox: agsh.SandboxFileConfig{Backend: "off", IsolateWrites: true},
	}
	cfgOpen, err := fcOpen.BuildConfig(ws, false)
	if err != nil {
		t.Fatal(err)
	}
	shOpen, err := agsh.New(cfgOpen)
	if err != nil {
		t.Fatal(err)
	}
	defer shOpen.Close()
	if r := shOpen.Run(context.Background(), "cd /tmp && pwd"); r.ExitCode != 0 || r.Denied {
		t.Fatalf("expected cd /tmp allowed under DefaultRead=allow, got %+v", r)
	}
	if r := shOpen.Run(context.Background(), "echo no > "+tmpFile); !r.Denied {
		t.Fatalf("expected /tmp write still denied under IsolateWrites=true, got %+v", r)
	}
}

func TestSDKNeverAutoLoadsDiskConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".config", "agsh")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cliCfg := `{"read_only":true,"env":{"set":{"FROM_CLI_DISK_CFG":"leaked"}}}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cliCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	sh, err := agsh.New(agsh.Config{Dir: ws})
	if err != nil {
		t.Fatalf("agsh.New: %v", err)
	}
	defer sh.Close()

	rEnv := sh.Run(context.Background(), `echo "v=$FROM_CLI_DISK_CFG"`)
	if rEnv.ExitCode != 0 || strings.TrimSpace(rEnv.Stdout.Text) != "v=" {
		t.Fatalf("SDK leaked env from ~/.config/agsh/config.json: %+v", rEnv)
	}
}
