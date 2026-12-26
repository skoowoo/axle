package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func TestResolveShellConfigPrecedence(t *testing.T) {
	ws := t.TempDir()
	homeDir := t.TempDir()
	homeCfg := filepath.Join(homeDir, "agsh.json")
	projCfg := filepath.Join(ws, ".axle", "agsh.json")
	explicitCfg := filepath.Join(t.TempDir(), "custom.json")

	// 1. Neither project nor home exists -> built-in unified 8/10 default (standard).
	fc, label, loaded, err := resolveShellConfigWithHome("", ws, homeCfg)
	if err != nil || fc.Mode != "bypass" || label != "standard" || loaded != "" || !fc.Command.DenyCatastrophicRM || len(fc.Command.AskCategories) == 0 || len(fc.Command.Deny) == 0 {
		t.Fatalf("expected built-in standard default, got mode=%q label=%q loaded=%q denyCatRM=%v askCats=%v deny=%d err=%v", fc.Mode, label, loaded, fc.Command.DenyCatastrophicRM, fc.Command.AskCategories, len(fc.Command.Deny), err)
	}

	// 1b. Bare bypass config without guardrails displays as "bypass", not "agsh".
	bareBypassCfg := filepath.Join(t.TempDir(), "bare-bypass.json")
	if err := os.WriteFile(bareBypassCfg, []byte(`{"mode":"bypass"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, bareLabel, _, err := resolveShellConfigWithHome(bareBypassCfg, ws, homeCfg); err != nil || bareLabel != "bypass" {
		t.Fatalf("expected bare bypass label=%q, got %q err=%v", "bypass", bareLabel, err)
	}

	// 2. Home ~/.config/axle/agsh.json exists, cwd has no .axle/agsh.json -> loads home.
	if err := os.WriteFile(homeCfg, []byte(`{"mode":"allowlist","command":{"allow":["go test"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = resolveShellConfigWithHome("", ws, homeCfg)
	if err != nil || fc.Mode != "allowlist" || label != "allowlist" || loaded != homeCfg {
		t.Fatalf("expected home agsh.json, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}

	// 3. Project <cwd>/.axle/agsh.json takes precedence over home.
	if err := os.MkdirAll(filepath.Dir(projCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projCfg, []byte(`{"mode":"readonly","path":{"root":"."}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = resolveShellConfigWithHome("", ws, homeCfg)
	if err != nil || fc.Mode != "readonly" || label != "readonly" || loaded != projCfg {
		t.Fatalf("expected project .axle/agsh.json precedence, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}

	// 4. Explicit --shell-config overrides project and home.
	if err := os.WriteFile(explicitCfg, []byte(`{"mode":"ask","command":{"allow":["git commit"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = resolveShellConfigWithHome(explicitCfg, ws, homeCfg)
	if err != nil || fc.Mode != "ask" || loaded != explicitCfg {
		t.Fatalf("expected explicit --shell-config override, got mode=%q loaded=%q err=%v", fc.Mode, loaded, err)
	}

	// 5. Missing explicit path fails fast.
	if _, _, _, err := resolveShellConfigWithHome(filepath.Join(ws, "missing.json"), ws, homeCfg); err == nil {
		t.Fatal("expected error for missing explicit --shell-config")
	}
}

func TestHeadlessPolicyApproverFailsClosed(t *testing.T) {
	ok, err := headlessPolicyApprover().Approve(context.Background(), runtime.ToolCall{Name: "write"}, "network command")
	if ok || err == nil || !strings.Contains(err.Error(), ".axle/agsh.json") || !strings.Contains(err.Error(), "--shell-config") {
		t.Fatalf("expected fail-closed agsh policy guidance, ok=%v err=%v", ok, err)
	}
}

func TestHeadlessRunError(t *testing.T) {
	if err := headlessRunError(&runtime.RunResult{StopReason: "end_turn"}); err != nil {
		t.Fatalf("successful run should not error: %v", err)
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: "max_steps"}); err == nil {
		t.Fatal("expected max_steps to fail the process")
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: "max_tokens"}); err == nil {
		t.Fatal("expected max_tokens truncation to fail the process")
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: "token_budget"}); err == nil {
		t.Fatal("expected token_budget to fail the process")
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: "suspended"}); err == nil {
		t.Fatal("expected suspended to fail the headless process")
	}
}

func TestResolveCLICwdSafetyAndNormalization(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Explicit missing path fails fast.
	if _, _, err := resolveCLICwd(filepath.Join(home, "does-not-exist")); err == nil {
		t.Fatal("expected error for non-existent --cwd")
	}

	// Explicit existing directory resolves to clean absolute path.
	proj := filepath.Join(home, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	got, notice, err := resolveCLICwd("~/proj")
	if err != nil || got != proj || notice != "" {
		t.Fatalf("resolveCLICwd(~/proj) = (%q, %q, %v), want (%q, \"\", nil)", got, notice, err, proj)
	}

	// Home and filesystem root are classified as broad roots.
	if !isBroadWorkspaceRoot(home) || !isBroadWorkspaceRoot(string(filepath.Separator)) {
		t.Fatalf("expected home and root to be classified as broad roots")
	}
	if isBroadWorkspaceRoot(proj) {
		t.Fatalf("project subdir should not be classified as broad root")
	}
}

func TestDumpContextInterceptorValidation(t *testing.T) {
	if _, err := buildDumpContextInterceptor("-", false); err == nil {
		t.Fatal("expected --dump-context - to be rejected in TUI mode")
	}
	if ic, err := buildDumpContextInterceptor("-", true); err != nil || ic == nil {
		t.Fatalf("expected --dump-context - allowed in headless/acp mode, err=%v", err)
	}
	if ic, err := buildDumpContextInterceptor(t.TempDir(), false); err != nil || ic == nil {
		t.Fatalf("expected directory target allowed in TUI mode, err=%v", err)
	}
}

func TestPromptSubcommandOfflinePreview(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("Rule: keep it simple.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := newPromptCmd()
	cmd.SetArgs([]string{"--cwd", ws})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("axle prompt failed offline: %v", err)
	}
}

func emitSampleHeadlessRun(sink runtime.EventSink) {
	sink.Emit(runtime.Event{Type: runtime.EventStepStart, Step: 1})
	sink.Emit(runtime.Event{Type: runtime.EventThoughtDelta, Delta: "plan the review"})
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: "Checking modified files first."})
	sink.Emit(runtime.Event{Type: runtime.EventToolStart, ToolCall: &runtime.ToolCall{ID: "t1", Name: "read", Input: []byte(`{"path":"/repo/README.md"}`)}})
	sink.Emit(runtime.Event{Type: runtime.EventToolEnd, ToolResult: &runtime.ToolResult{ToolCallID: "t1", Name: "read", Content: "readme body"}, DurationMs: 2})
	sink.Emit(runtime.Event{Type: runtime.EventToolStart, ToolCall: &runtime.ToolCall{ID: "t2", Name: "bash", Input: []byte(`{"command":"rg TODO cli"}`)}})
	sink.Emit(runtime.Event{Type: runtime.EventToolEnd, ToolResult: &runtime.ToolResult{ToolCallID: "t2", Name: "bash", Content: "cli/root.go:1: TODO"}, DurationMs: 5})
	sink.Emit(runtime.Event{Type: runtime.EventStepStart, Step: 2})
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: "Final clean answer."})
	sink.Emit(runtime.Event{
		Type:       runtime.EventRunEnd,
		Step:       2,
		StopReason: "end_turn",
		DurationMs: 900,
		Usage:      &runtime.Usage{InputTokens: 6332, CacheReadTokens: 6144, OutputTokens: 33},
	})
}

func TestHeadlessTextSinkLevel0PureStdout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sink := newHeadlessTextSinkTo(&stdout, &stderr, 0, "/repo")
	emitSampleHeadlessRun(sink)

	if got := stdout.String(); got != "Final clean answer.\n" {
		t.Fatalf("stdout must contain ONLY final answer without intermediate narration, got %q", got)
	}
	if got := stderr.String(); got != "" {
		t.Fatalf("level 0 stderr should be empty on clean run, got %q", got)
	}
}

func TestHeadlessTextSinkLevel1CompactProgress(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sink := newHeadlessTextSinkTo(&stdout, &stderr, 1, "/repo")
	emitSampleHeadlessRun(sink)

	if got := stdout.String(); got != "Final clean answer.\n" {
		t.Fatalf("stdout = %q", got)
	}
	got := stderr.String()
	for _, want := range []string{
		"▸ Checking modified files first.",
		"✓ explored 2 items:",
		"· thinking",
		"in 6332 (cache 6144) · out 33 · 2 step(s) · 0.9s",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("-v stderr missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "plan the review") {
		t.Fatalf("-v should summarize thinking rather than dumping raw monologue:\n%s", got)
	}
	if strings.Index(got, "· thinking") > strings.Index(got, "· in 6332") {
		t.Fatalf("-v should emit thinking summary before final usage footer:\n%s", got)
	}
}

func TestHeadlessTextSinkLevel2DetailedTools(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sink := newHeadlessTextSinkTo(&stdout, &stderr, 2, "/repo")
	emitSampleHeadlessRun(sink)

	if got := stdout.String(); got != "Final clean answer.\n" {
		t.Fatalf("stdout = %q", got)
	}
	got := stderr.String()
	for _, want := range []string{
		"▸ Checking modified files first.",
		"✓ read  README.md  (2ms, 11 bytes)",
		"✓ bash  rg TODO cli  (5ms, 19 bytes)",
		"· thinking (step 1 ·",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("-vv stderr missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "plan the review") {
		t.Fatalf("-vv should not dump raw thinking text:\n%s", got)
	}
}

func TestHeadlessTextSinkLevel3RawDiagnostic(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sink := newHeadlessTextSinkTo(&stdout, &stderr, 3, "/repo")
	emitSampleHeadlessRun(sink)

	if got := stdout.String(); got != "Final clean answer.\n" {
		t.Fatalf("stdout = %q", got)
	}
	got := stderr.String()
	for _, want := range []string{
		"[thinking] plan the review",
		`[tool] read {"path":"/repo/README.md"}`,
		"✓ read  README.md",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("-vvv stderr missing %q:\n%s", want, got)
		}
	}
}

func TestHeadlessTextSinkWarnsOnMaxTokens(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sink := newHeadlessTextSinkTo(&stdout, &stderr, 0, "/repo")
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: "Partial answer"})
	sink.Emit(runtime.Event{Type: runtime.EventRunEnd, Step: 1, StopReason: "max_tokens"})

	if !strings.Contains(stderr.String(), "output truncated") {
		t.Fatalf("expected max_tokens truncation warning on stderr, got %q", stderr.String())
	}
}

func TestHeadlessJSONSinkCoalescesDeltas(t *testing.T) {
	var buf bytes.Buffer
	sink := newHeadlessJSONSink(&buf, true)
	sink.Emit(runtime.Event{Type: runtime.EventRunStart, SessionID: "sess-1", Status: "working"})
	sink.Emit(runtime.Event{Type: runtime.EventThoughtDelta, SessionID: "sess-1", Step: 1, Delta: "The"})
	sink.Emit(runtime.Event{Type: runtime.EventThoughtDelta, SessionID: "sess-1", Step: 1, Delta: " user"})
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, SessionID: "sess-1", Step: 1, Delta: "AX"})
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, SessionID: "sess-1", Step: 1, Delta: "LE"})
	sink.Emit(runtime.Event{Type: runtime.EventRunEnd, SessionID: "sess-1", Step: 1, StopReason: "end_turn"})
	sink.Flush()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 coalesced events, got %d:\n%s", len(lines), buf.String())
	}
	var thought, text, start runtime.Event
	if err := json.Unmarshal([]byte(lines[0]), &start); err != nil {
		t.Fatal(err)
	}
	if start.SessionID != "" {
		t.Fatalf("expected omitted sessionId, got %q", start.SessionID)
	}
	if err := json.Unmarshal([]byte(lines[1]), &thought); err != nil {
		t.Fatal(err)
	}
	if thought.Type != runtime.EventThoughtDelta || thought.Delta != "The user" {
		t.Fatalf("unexpected thought event: %+v", thought)
	}
	if err := json.Unmarshal([]byte(lines[2]), &text); err != nil {
		t.Fatal(err)
	}
	if text.Type != runtime.EventTextDelta || text.Delta != "AXLE" {
		t.Fatalf("unexpected text event: %+v", text)
	}
}
