package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agsh"
)

func TestCLIShCompatibleAndJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := run([]string{"--readonly", "--cwd=" + ws, "-c", "echo hi"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "hi" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--readonly", "--cwd=" + ws, "--json", "-c", "CMD=rm; $CMD -rf foo"}, strings.NewReader(""), &stdout, &stderr)
	if code != 126 {
		t.Fatalf("expected 126 on readonly denial, got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var res agsh.Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal result JSON: %v (raw=%q)", err, stdout.String())
	}
	if !res.Denied || res.ExitCode != 126 {
		t.Fatalf("unexpected json result: %+v", res)
	}
}

func TestCLIConfigFileAndOverrides(t *testing.T) {
	ws := t.TempDir()
	auditPath := filepath.Join(ws, "audit.jsonl")
	cfgPath := filepath.Join(ws, "agsh.json")

	cfgJSON := `{
		"path": {
			"allow_write": ["allowed.txt"],
			"deny_write": [".git/hooks"]
		},
		"env": {
			"deny_sensitive": true,
			"allow": ["AGSH_TEST_PASS_TOKEN"],
			"deny": ["CORP_*"],
			"set": { "AGSH_CUSTOM_VAR": "from-cfg" }
		},
		"sandbox": {
			"backend": "off"
		},
		"output": {
			"max_bytes": 128,
			"sanitize": true
		},
		"audit_log": ` + mustJSON(auditPath) + `
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	// 1. inspect reports command categories cleanly.
	code := run([]string{"inspect", "--json", "ls && rm -rf tmp"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected 0 from inspect, got %d (stderr=%q)", code, stderr.String())
	}
	var ins agsh.Inspection
	if err := json.Unmarshal(stdout.Bytes(), &ins); err != nil {
		t.Fatalf("unmarshal inspect JSON: %v (raw=%q)", err, stdout.String())
	}
	if len(ins.Commands) != 2 || ins.Commands[0].Category != agsh.CategoryReadOnly || ins.Commands[1].Category != agsh.CategoryDestructive {
		t.Fatalf("unexpected inspect payload: %+v", ins)
	}

	// 2. Config scrubs sensitive/denied env, preserves allow, injects set, and writes audit log.
	t.Setenv("AGSH_TEST_SECRET_KEY", "super-secret")
	t.Setenv("CORP_INTERNAL", "corp-secret")
	t.Setenv("AGSH_TEST_PASS_TOKEN", "kept-value")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--config=" + cfgPath, "--cwd=" + ws, "-c", "touch ok.txt && echo \"$AGSH_TEST_PASS_TOKEN|$AGSH_CUSTOM_VAR\""}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "kept-value|from-cfg" {
		t.Fatalf("config run failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(ws, "ok.txt")); err != nil {
		t.Fatalf("expected ok.txt to be created: %v", err)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(raw), `"run_start"`) {
		t.Fatalf("expected audit log with run_start, err=%v raw=%q", err, string(raw))
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--config=" + cfgPath, "--cwd=" + ws, "-c", "printenv"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || strings.Contains(stdout.String(), "AGSH_TEST_SECRET_KEY") || strings.Contains(stdout.String(), "CORP_INTERNAL") {
		t.Fatalf("secret/corp env vars should have been scrubbed: code=%d stdout=%q", code, stdout.String())
	}

	// 3. CLI --readonly blocks file writes.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--config=" + cfgPath, "--readonly", "--cwd=" + ws, "-c", "echo hi > blocked.txt"}, strings.NewReader(""), &stdout, &stderr)
	if code != 126 {
		t.Fatalf("expected --readonly override to deny write, got code=%d stderr=%q", code, stderr.String())
	}

	// 4. Unknown JSON fields are rejected with exit code 2.
	badCfg := filepath.Join(ws, "bad.json")
	if err := os.WriteFile(badCfg, []byte(`{"unknown_field": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--config=" + badCfg, "-c", "echo hi"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 on unknown config field, got %d", code)
	}
}

func TestCLIDefaultHomeConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := t.TempDir()

	cfgDir := filepath.Join(home, ".config", "agsh")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	homeCfg := `{"read_only": true, "sandbox": {"backend": "off"}}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(homeCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"--cwd=" + ws, "-c", "touch blocked-by-home.txt"}, strings.NewReader(""), &stdout, &stderr)
	if code != 126 {
		t.Fatalf("expected default home readonly config to block touch, got code=%d stderr=%q", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--config=-", "--cwd=" + ws, "-c", "touch allowed.txt"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected --config=- to ignore home config, got code=%d stderr=%q", code, stderr.String())
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.json")
	fc, err := agsh.LoadConfigFile(examplePath)
	if err != nil {
		t.Fatalf("load config.example.json: %v", err)
	}
	cfg, err := fc.BuildConfig(t.TempDir(), false)
	if err != nil {
		t.Fatalf("BuildConfig(config.example.json): %v", err)
	}
	if cfg.Audit != nil {
		_ = cfg.Audit.Close()
	}
}

func TestCLIDefaultSafePostureWithoutConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OPENAI_API_KEY", "sk-must-be-scrubbed")
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := run([]string{"--cwd=" + ws, "-c", `echo "k=$OPENAI_API_KEY"`}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "k=" {
		t.Fatalf("expected sensitive env scrubbed by default: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--cwd=" + ws, "-c", `cat < "$HOME/.ssh/id_rsa"`}, strings.NewReader(""), &stdout, &stderr)
	if code != 126 {
		t.Fatalf("expected sensitive path read denied by default: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestCLIDoctor(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"doctor", "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doctor --json failed: code=%d stderr=%q", code, stderr.String())
	}
	var rep agsh.DoctorReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v (raw=%q)", err, stdout.String())
	}
	if rep.OS == "" || len(rep.Backends) != 2 {
		t.Fatalf("unexpected doctor report: %+v", rep)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("doctor failed: code=%d stderr=%q", code, stderr.String())
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
