package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/agsh/policy"
	"github.com/skoowoo/agsh/runtime"
	"github.com/skoowoo/agsh/sandbox"
)

func TestCLIShCompatibleAndJSON(t *testing.T) {
	ws := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := run([]string{"--mode=readonly", "--root=" + ws, "--cwd=" + ws, "-c", "echo hi"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || strings.TrimSpace(stdout.String()) != "hi" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// JSON output on policy denial.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--mode=readonly", "--root=" + ws, "--cwd=" + ws, "--json", "-c", "CMD=rm; $CMD -rf foo"}, strings.NewReader(""), &stdout, &stderr)
	if code != 126 {
		t.Fatalf("expected 126 on policy denial, got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var res runtime.Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal result JSON: %v (raw=%q)", err, stdout.String())
	}
	if !res.Denied || res.ExitCode != 126 {
		t.Fatalf("unexpected json result: %+v", res)
	}
}

func TestCLIExplainAndAuditLog(t *testing.T) {
	ws := t.TempDir()
	auditPath := filepath.Join(ws, "audit.jsonl")
	var stdout, stderr bytes.Buffer

	code := run([]string{"explain", "--mode=readonly", "--json", "git status && rm -rf tmp"}, strings.NewReader(""), &stdout, &stderr)
	if code != 126 {
		t.Fatalf("expected 126 from explain deny, got %d", code)
	}
	var exp struct {
		Overall  string                    `json:"overall"`
		Commands []policy.ExplainedCommand `json:"commands"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &exp); err != nil {
		t.Fatalf("unmarshal explain JSON: %v (raw=%q)", err, stdout.String())
	}
	if exp.Overall != "deny" || len(exp.Commands) != 2 {
		t.Fatalf("unexpected explain payload: %+v", exp)
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--mode=readonly", "--root=" + ws, "--cwd=" + ws, "--audit-log=" + auditPath, "-c", "echo audited"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(raw), `"run_start"`) {
		t.Fatalf("expected audit log with run_start, err=%v raw=%q", err, string(raw))
	}
}

func TestCLIDoctorAndScrubEnv(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"doctor", "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doctor --json failed: code=%d stderr=%q", code, stderr.String())
	}
	var rep sandbox.DoctorReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v (raw=%q)", err, stdout.String())
	}
	if rep.OS == "" || len(rep.Backends) != 2 {
		t.Fatalf("unexpected doctor report: %+v", rep)
	}

	// Human-readable doctor output.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("doctor failed: code=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "backends:") {
		t.Fatalf("unexpected doctor text:\n%s", stdout.String())
	}

	// Verify --scrub-env strips secret keys while --pass-env preserves explicit keys.
	t.Setenv("AGSH_TEST_SECRET_KEY", "super-secret")
	t.Setenv("AGSH_TEST_PASS_TOKEN", "kept-value")
	ws := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"--mode=readonly", "--sandbox=off", "--root=" + ws, "--cwd=" + ws,
		"--scrub-env", "--pass-env=AGSH_TEST_PASS_TOKEN",
		"-c", "printenv",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("scrub-env run failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "AGSH_TEST_SECRET_KEY") {
		t.Fatalf("AGSH_TEST_SECRET_KEY should have been scrubbed")
	}
	if !strings.Contains(stdout.String(), "AGSH_TEST_PASS_TOKEN=kept-value") {
		t.Fatalf("AGSH_TEST_PASS_TOKEN should have been preserved")
	}
}
