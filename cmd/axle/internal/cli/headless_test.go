package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

func TestResolveRulesFilePrecedence(t *testing.T) {
	ws := t.TempDir()
	homeDir := t.TempDir()
	homeCfg := filepath.Join(homeDir, "permissions.json")
	projCfg := filepath.Join(ws, ".axle", "permissions.json")
	explicitCfg := filepath.Join(t.TempDir(), "custom.json")

	// 1. Neither project nor home exists -> built-in standard preset.
	fc, label, loaded, err := host.ResolveRulesFileWithHome("", ws, homeCfg)
	if err != nil || fc.Mode != "standard" || label != "standard" || loaded != "" {
		t.Fatalf("expected built-in standard default, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}

	// 1b. Delta policy omitting "mode" defaults cleanly to "standard".
	bareAllowCfg := filepath.Join(t.TempDir(), "bare-allow.json")
	if err := os.WriteFile(bareAllowCfg, []byte(`{"command":{"allow":["go test"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, bareLabel, _, err := host.ResolveRulesFileWithHome(bareAllowCfg, ws, homeCfg); err != nil || bareLabel != "standard" {
		t.Fatalf("expected standard label for delta policy without mode, got %q err=%v", bareLabel, err)
	}

	// 2. Home ~/.config/axle/permissions.json exists, cwd has no .axle/permissions.json -> loads home.
	if err := os.WriteFile(homeCfg, []byte(`{"mode":"supervised","command":{"allow":["go test"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = host.ResolveRulesFileWithHome("", ws, homeCfg)
	if err != nil || fc.Mode != "supervised" || label != "supervised" || loaded != homeCfg {
		t.Fatalf("expected home permissions.json, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}

	// 3. Project <cwd>/.axle/permissions.json takes precedence over home.
	if err := os.MkdirAll(filepath.Dir(projCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projCfg, []byte(`{"mode":"readonly"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = host.ResolveRulesFileWithHome("", ws, homeCfg)
	if err != nil || fc.Mode != "readonly" || label != "readonly" || loaded != projCfg {
		t.Fatalf("expected project .axle/permissions.json precedence, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}

	// 4. Explicit --permission-rules overrides project and home.
	if err := os.WriteFile(explicitCfg, []byte(`{"mode":"permissive","command":{"ask":["git push"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = host.ResolveRulesFileWithHome(explicitCfg, ws, homeCfg)
	if err != nil || fc.Mode != "permissive" || label != "permissive" || loaded != explicitCfg {
		t.Fatalf("expected explicit --permission-rules override, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}

	// 5. Missing explicit path fails fast.
	if _, _, _, err := host.ResolveRulesFileWithHome(filepath.Join(ws, "missing.json"), ws, homeCfg); err == nil {
		t.Fatal("expected error for missing explicit --permission-rules")
	}

	// 6. Legacy .axle/policy.json loads when permissions.json is absent.
	legacyWS := t.TempDir()
	legacyProj := filepath.Join(legacyWS, ".axle", "policy.json")
	if err := os.MkdirAll(filepath.Dir(legacyProj), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyProj, []byte(`{"mode":"supervised"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = host.ResolveRulesFileWithHome("", legacyWS, filepath.Join(t.TempDir(), "permissions.json"))
	if err != nil || fc.Mode != "supervised" || label != "supervised" || loaded != legacyProj {
		t.Fatalf("expected legacy project policy.json, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}

	// 7. Project permissions.json still wins over legacy policy.json.
	if err := os.MkdirAll(filepath.Join(legacyWS, ".axle"), 0o755); err != nil {
		t.Fatal(err)
	}
	newProj := filepath.Join(legacyWS, ".axle", "permissions.json")
	if err := os.WriteFile(newProj, []byte(`{"mode":"readonly"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fc, label, loaded, err = host.ResolveRulesFileWithHome("", legacyWS, filepath.Join(t.TempDir(), "permissions.json"))
	if err != nil || fc.Mode != "readonly" || label != "readonly" || loaded != newProj {
		t.Fatalf("expected permissions.json over legacy policy.json, got mode=%q label=%q loaded=%q err=%v", fc.Mode, label, loaded, err)
	}
}

func TestHeadlessPolicyApproverFailsClosed(t *testing.T) {
	ok, err := headlessApprover().Approve(context.Background(), runtime.ToolCall{Name: "write"}, "network command")
	if ok || err == nil || !strings.Contains(err.Error(), ".axle/permissions.json") || !strings.Contains(err.Error(), "--permission-rules") {
		t.Fatalf("expected fail-closed permission policy guidance, ok=%v err=%v", ok, err)
	}
	kind, retryable := runtime.ClassifyError(err)
	if kind != ErrKindPermission || retryable {
		t.Fatalf("expected permission non-retryable error, got kind=%q retryable=%v", kind, retryable)
	}
	ce := classifyError(err)
	if ce.ExitCode != ExitPermission {
		t.Fatalf("expected exit code %d, got %d", ExitPermission, ce.ExitCode)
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
	} else if ce := classifyError(err); ce.Kind != ErrKindTruncated || ce.ExitCode != ExitRuntime {
		t.Fatalf("unexpected max_tokens error: %+v", ce)
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: "token_budget"}); err == nil {
		t.Fatal("expected token_budget to fail the process")
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: "suspended"}); err == nil {
		t.Fatal("expected suspended to fail the headless process")
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: runtime.StopRepeatFail}); err == nil {
		t.Fatal("expected repeat_fail to fail the headless process")
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: runtime.StopMaxDuration}); err == nil {
		t.Fatal("expected max_duration to fail the headless process")
	} else if ce := classifyError(err); ce.Kind != ErrKindTimeout || ce.ExitCode != ExitTimeout {
		t.Fatalf("unexpected max_duration error: %+v", ce)
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: runtime.StopCancelled}); err == nil {
		t.Fatal("expected cancelled to fail the headless process")
	} else if ce := classifyError(err); ce.Kind != ErrKindCancelled || ce.ExitCode != ExitInterrupted {
		t.Fatalf("unexpected cancelled error: %+v", ce)
	}
	if err := headlessRunError(&runtime.RunResult{StopReason: runtime.StopRefusal}); err == nil {
		t.Fatal("expected refusal to fail the headless process")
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
	if !host.IsBroadWorkspaceRoot(home) || !host.IsBroadWorkspaceRoot(string(filepath.Separator)) {
		t.Fatalf("expected home and root to be classified as broad roots")
	}
	if host.IsBroadWorkspaceRoot(proj) {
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

func emitSampleHeadlessRun(sink runtime.EventSink) {
	sink.Emit(runtime.Event{Type: runtime.EventStepStart, Step: 1})
	sink.Emit(runtime.Event{Type: runtime.EventThoughtDelta, Delta: "plan the review"})
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: "Checking modified files first."})
	sink.Emit(runtime.Event{Type: runtime.EventToolStart, ToolCall: &runtime.ToolCall{ID: "t1", Name: "read", Input: []byte(`{"path":"/repo/README.md"}`), ReadOnly: true}})
	sink.Emit(runtime.Event{Type: runtime.EventToolEnd, ToolResult: &runtime.ToolResult{ToolCallID: "t1", Name: "read", Content: "readme body"}, DurationMs: 2})
	sink.Emit(runtime.Event{Type: runtime.EventToolStart, ToolCall: &runtime.ToolCall{ID: "t2", Name: "bash", Input: []byte(`{"command":"rg TODO cli"}`), ReadOnly: true}})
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

func TestHeadlessTextSinkMarkdownTTYvsPipe(t *testing.T) {
	md := "# Title\n\n- **bold** item with `code`\n\n| item | status |\n| --- | --- |\n| table | ok |\n"

	// Non-TTY pipe: pure Markdown, zero ANSI escapes.
	var pipeOut, pipeErr bytes.Buffer
	pipeSink := newHeadlessTextSinkTo(&pipeOut, &pipeErr, 0, "/repo")
	pipeSink.SetStyledStdout(false, 80)
	pipeSink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: md})
	pipeSink.Emit(runtime.Event{Type: runtime.EventRunEnd, Step: 1, StopReason: runtime.StopEndTurn})
	if got := pipeOut.String(); got != md {
		t.Fatalf("pipe stdout should preserve raw Markdown verbatim, got %q", got)
	}
	if ansi.Strip(pipeOut.String()) != pipeOut.String() {
		t.Fatalf("pipe stdout must not contain ANSI sequences: %q", pipeOut.String())
	}

	// TTY: rendered Markdown with clean bullet/heading formatting.
	var ttyOut, ttyErr bytes.Buffer
	ttySink := newHeadlessTextSinkTo(&ttyOut, &ttyErr, 0, "/repo")
	ttySink.SetStyledStdout(true, 80)
	ttySink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: md})
	ttySink.Emit(runtime.Event{Type: runtime.EventRunEnd, Step: 1, StopReason: runtime.StopEndTurn})
	stripped := ansi.Strip(ttyOut.String())
	if !strings.Contains(stripped, "Title") || !strings.Contains(stripped, "• bold item with") || !strings.Contains(stripped, "code") {
		t.Fatalf("expected rendered Markdown on TTY, got %q", stripped)
	}
	if !strings.Contains(stripped, "┌") || !strings.Contains(stripped, "table") || strings.Contains(stripped, "| item |") {
		t.Fatalf("expected rendered Markdown table on TTY, got %q", stripped)
	}
	if strings.Contains(stripped, "# Title") || strings.Contains(stripped, "**bold**") {
		t.Fatalf("expected raw Markdown syntax to be rendered on TTY, got %q", stripped)
	}
}

func TestHeadlessTextSinkPreservesPartialOnMaxTokensAndSuppressesOnError(t *testing.T) {
	// max_tokens keeps partial answer on stdout; error reporting is delegated to unified handler (no duplicate stderr).
	var stdout, stderr bytes.Buffer
	sink := newHeadlessTextSinkTo(&stdout, &stderr, 0, "/repo")
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: "Partial answer"})
	sink.Emit(runtime.Event{Type: runtime.EventRunEnd, Step: 1, StopReason: runtime.StopMaxTokens})
	if got := stdout.String(); got != "Partial answer\n" {
		t.Fatalf("expected partial answer on stdout for max_tokens, got %q", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected no duplicate stderr warning from sink itself, got %q", stderr.String())
	}

	// Aborted/errored run must NOT flush incomplete stepText to stdout or duplicate EventError on stderr.
	var errOut, errStderr bytes.Buffer
	errSink := newHeadlessTextSinkTo(&errOut, &errStderr, 0, "/repo")
	errSink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: "Incomplete narration"})
	errSink.Emit(runtime.Event{Type: runtime.EventError, Error: "boom"})
	errSink.Emit(runtime.Event{Type: runtime.EventRunEnd, Step: 1, StopReason: runtime.StopError})
	errSink.Flush()
	if errOut.Len() != 0 {
		t.Fatalf("errored run must not flush incomplete text to stdout, got %q", errOut.String())
	}
	if errStderr.Len() != 0 {
		t.Fatalf("EventError should not print duplicate stderr from sink on fatal StopError, got %q", errStderr.String())
	}

	// Non-fatal EventError (e.g. compact failed while run continues to end_turn) MUST surface on stderr.
	var nfOut, nfErr bytes.Buffer
	nfSink := newHeadlessTextSinkTo(&nfOut, &nfErr, 0, "/repo")
	nfSink.Emit(runtime.Event{Type: runtime.EventCompactStart, Status: "budget"})
	nfSink.Emit(runtime.Event{Type: runtime.EventError, Error: "compact failed: timeout"})
	nfSink.Emit(runtime.Event{Type: runtime.EventCompactEnd, Status: "failed"})
	nfSink.Emit(runtime.Event{Type: runtime.EventTextDelta, Delta: "Recovered answer"})
	nfSink.Emit(runtime.Event{Type: runtime.EventRunEnd, Step: 1, StopReason: runtime.StopEndTurn})
	if got := nfOut.String(); got != "Recovered answer\n" {
		t.Fatalf("expected final answer on stdout, got %q", got)
	}
	if !strings.Contains(nfErr.String(), "warning: compact failed: timeout") {
		t.Fatalf("expected non-fatal EventError warning on stderr, got %q", nfErr.String())
	}
}

func TestHeadlessStreamJSONSinkStreamsImmediatelyAndClosesErrors(t *testing.T) {
	var buf bytes.Buffer
	sink := newHeadlessStreamJSONSink(&buf, true, map[string]any{
		"model":          "mock/test",
		"reasoning":      "medium",
		"permissionMode": "standard",
	})
	sink.EmitWarning("mcp", "MCP docs offline: refused", map[string]any{"server": "docs"})
	sink.Emit(runtime.Event{Type: runtime.EventRunStart, RunID: "r1", SessionID: "sess-1", Status: "working"})
	sink.Emit(runtime.Event{Type: runtime.EventThoughtDelta, RunID: "r1", SessionID: "sess-1", Step: 1, Delta: "The"})
	sink.Emit(runtime.Event{Type: runtime.EventThoughtDelta, RunID: "r1", SessionID: "sess-1", Step: 1, Delta: " user"})
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, RunID: "r1", SessionID: "sess-1", Step: 1, Delta: "AX"})
	sink.Emit(runtime.Event{Type: runtime.EventTextDelta, RunID: "r1", SessionID: "sess-1", Step: 1, Delta: "LE"})
	sink.Emit(runtime.Event{Type: runtime.EventRunEnd, RunID: "r1", SessionID: "sess-1", Step: 1, StopReason: runtime.StopEndTurn})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 real-time NDJSON events (warning + start + 4 deltas + end), got %d:\n%s", len(lines), buf.String())
	}
	var warnEv, startEv, t1, t2, x1, x2 runtime.Event
	for i, dst := range []*runtime.Event{&warnEv, &startEv, &t1, &t2, &x1, &x2} {
		if err := json.Unmarshal([]byte(lines[i]), dst); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
	}
	if warnEv.Type != runtime.EventStatus || warnEv.Meta["level"] != "warning" || warnEv.Meta["component"] != "mcp" {
		t.Fatalf("unexpected warning event: %+v", warnEv)
	}
	if startEv.SessionID != "" || startEv.Meta["model"] != "mock/test" {
		t.Fatalf("unexpected run_start event: %+v", startEv)
	}
	if t1.Delta != "The" || t2.Delta != " user" || x1.Delta != "AX" || x2.Delta != "LE" {
		t.Fatalf("expected uncoalesced real-time deltas, got %q %q %q %q", t1.Delta, t2.Delta, x1.Delta, x2.Delta)
	}

	// Verify CloseWithError closes open runs with error + run_end and avoids duplicates.
	var errBuf bytes.Buffer
	errSink := newHeadlessStreamJSONSink(&errBuf, false, nil)
	errSink.Emit(runtime.Event{Type: runtime.EventRunStart, RunID: "r2", SessionID: "s2", Status: "working"})
	ce := permissionError("blocked in headless mode", "use --permission-mode permissive")
	errSink.CloseWithError(ce, runtime.StopError, &runtime.RunResult{RunID: "r2", SessionID: "s2", Steps: 1, Duration: 50 * time.Millisecond})
	if !ce.Reported {
		t.Fatal("expected ce.Reported = true after CloseWithError")
	}
	errLines := strings.Split(strings.TrimSpace(errBuf.String()), "\n")
	if len(errLines) != 3 {
		t.Fatalf("expected 3 events (run_start, error, run_end), got %d:\n%s", len(errLines), errBuf.String())
	}
	var evErr, evEnd runtime.Event
	_ = json.Unmarshal([]byte(errLines[1]), &evErr)
	_ = json.Unmarshal([]byte(errLines[2]), &evEnd)
	if evErr.Type != runtime.EventError || evErr.ErrorKind != ErrKindPermission || evErr.Meta["hint"] != "use --permission-mode permissive" {
		t.Fatalf("unexpected error event: %+v", evErr)
	}
	if evEnd.Type != runtime.EventRunEnd || evEnd.StopReason != runtime.StopError {
		t.Fatalf("unexpected closing run_end event: %+v", evEnd)
	}
}

func TestWriteHeadlessJSONResultSuccessAndFailure(t *testing.T) {
	// Success with structured output.
	var okBuf bytes.Buffer
	res := &runtime.RunResult{
		RunID:      "run-1",
		SessionID:  "sess-1",
		Message:    runtime.Message{Role: runtime.RoleAssistant, Model: "mock/m1", Blocks: []runtime.ContentBlock{runtime.TextBlock(`{"status":"ok"}`)}},
		Steps:      2,
		TotalUsage: runtime.Usage{InputTokens: 100, OutputTokens: 20},
		StopReason: runtime.StopEndTurn,
		Duration:   350 * time.Millisecond,
	}
	typed := &axle.TypedResult[json.RawMessage]{Raw: `{"status":"ok"}`, Result: res}
	if err := writeHeadlessJSONResult(&okBuf, res, typed, nil, "mock/m1", false, []string{"MCP docs offline"}); err != nil {
		t.Fatalf("writeHeadlessJSONResult ok: %v", err)
	}
	var doc headlessJSONResult
	if err := json.Unmarshal(okBuf.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal ok json: %v\n%s", err, okBuf.String())
	}
	var structured map[string]string
	if err := json.Unmarshal(doc.Structured, &structured); err != nil {
		t.Fatalf("unmarshal structured field: %v", err)
	}
	if !doc.OK || doc.SessionID != "sess-1" || structured["status"] != "ok" || len(doc.Warnings) != 1 {
		t.Fatalf("unexpected ok json result: %+v", doc)
	}

	// Failure returns reportedError and single valid JSON document.
	var failBuf bytes.Buffer
	ce := schemaError("axle: structured output failed after 2 repair attempt(s): invalid JSON", errors.New("bad"))
	err := writeHeadlessJSONResult(&failBuf, res, nil, ce, "mock/m1", true, nil)
	if err == nil {
		t.Fatal("expected reported error")
	}
	var outCE *Error
	if !errors.As(err, &outCE) || !outCE.Reported || outCE.ExitCode != ExitRuntime {
		t.Fatalf("expected reported Error, got %+v", err)
	}
	var failDoc headlessJSONResult
	if uerr := json.Unmarshal(failBuf.Bytes(), &failDoc); uerr != nil {
		t.Fatalf("unmarshal fail json: %v\n%s", uerr, failBuf.String())
	}
	if failDoc.OK || failDoc.SessionID != "" || failDoc.Error == nil || failDoc.Error.Kind != ErrKindSchemaValidation {
		t.Fatalf("unexpected fail json result: %+v", failDoc)
	}
}

func TestExecuteUnifiedErrorFormatsAndExitCodes(t *testing.T) {
	emptyCfg := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AXLE_CONFIG", emptyCfg)
	t.Setenv("AXLE_DATA_DIR", t.TempDir())
	for _, env := range []string{"DEEPSEEK_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "OPENCODE_API_KEY", "AXLE_COMPAT_BASE_URL", "AXLE_COMPAT_API_KEY"} {
		t.Setenv(env, "")
	}

	// 1. Missing provider in --format text -> single clean stderr error, empty stdout, exit 2.
	var out, errBuf bytes.Buffer
	code := executeWithIO(context.Background(), []string{"-p", "hi", "--format", "text"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage {
		t.Fatalf("text missing provider exit code = %d, want %d (stderr=%q)", code, ExitUsage, errBuf.String())
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout, got %q", out.String())
	}
	if strings.Count(errBuf.String(), "no LLM provider configured") != 1 || !strings.Contains(errBuf.String(), "error [auth]:") {
		t.Fatalf("expected single formatted auth error on stderr, got %q", errBuf.String())
	}

	// 2. Missing provider in --format json -> single JSON error envelope on stdout, empty stderr, exit 2.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"-p", "hi", "--format", "json"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage {
		t.Fatalf("json missing provider exit code = %d, want %d", code, ExitUsage)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("json mode must not duplicate error on stderr, got %q", errBuf.String())
	}
	var env JSONErrorEnvelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("expected valid JSON error envelope on stdout, err=%v out=%q", err, out.String())
	}
	if env.OK || env.Error.Kind != runtime.ErrKindAuth || env.Error.ExitCode != ExitUsage {
		t.Fatalf("unexpected json error envelope: %+v", env)
	}

	// 3. Missing provider in --format stream-json -> NDJSON error event on stdout, empty stderr, exit 2.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"-p", "hi", "--format", "stream-json"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage {
		t.Fatalf("stream-json missing provider exit code = %d, want %d", code, ExitUsage)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("stream-json mode must not duplicate error on stderr, got %q", errBuf.String())
	}
	var ev runtime.Event
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &ev); err != nil {
		t.Fatalf("expected valid NDJSON error event on stdout, err=%v out=%q", err, out.String())
	}
	if ev.Type != runtime.EventError || ev.ErrorKind != runtime.ErrKindAuth {
		t.Fatalf("unexpected stream-json error event: %+v", ev)
	}

	// 4. Unknown flag before RunE still honors --format stream-json and --format json.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"-p", "hi", "--format", "stream-json", "--no-such-flag"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage || errBuf.Len() != 0 {
		t.Fatalf("unknown flag stream-json: code=%d stderr=%q stdout=%q", code, errBuf.String(), out.String())
	}
	var flagEv runtime.Event
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &flagEv); err != nil || flagEv.Type != runtime.EventError || flagEv.ErrorKind != ErrKindInvalidInput {
		t.Fatalf("expected invalid_input stream-json event, got %+v (raw=%q)", flagEv, out.String())
	}

	// 5. Root --version supports text and --format json; management subcommands reject stream-json and emit JSON errors.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"--version", "--format", "json"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitOK || errBuf.Len() != 0 {
		t.Fatalf("--version --format json: code=%d stderr=%q", code, errBuf.String())
	}
	var ver map[string]string
	if err := json.Unmarshal(out.Bytes(), &ver); err != nil || ver["version"] != Version {
		t.Fatalf("unexpected version json: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"-V"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitOK || strings.TrimSpace(out.String()) != Version {
		t.Fatalf("-V: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"models", "--format", "stream-json"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage || !strings.Contains(errBuf.String(), "stream-json") {
		t.Fatalf("expected management subcommand to reject stream-json, code=%d stderr=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"sessions", "show", "nonexistent-session", "--format", "json"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage || errBuf.Len() != 0 {
		t.Fatalf("sessions show missing --format json: code=%d stderr=%q stdout=%q", code, errBuf.String(), out.String())
	}
	var sessErr JSONErrorEnvelope
	if err := json.Unmarshal(out.Bytes(), &sessErr); err != nil || sessErr.OK || sessErr.Error.Kind != ErrKindSession {
		t.Fatalf("expected session JSON error envelope, got %+v (raw=%q)", sessErr, out.String())
	}
}

func TestCLISubcommandTrimmingAndValidations(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	dataDir := t.TempDir()
	t.Setenv("AXLE_CONFIG", cfgPath)
	t.Setenv("AXLE_DATA_DIR", dataDir)
	for _, env := range []string{"DEEPSEEK_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "OPENCODE_API_KEY", "AXLE_COMPAT_API_KEY"} {
		t.Setenv(env, "")
	}
	t.Setenv("AXLE_COMPAT_BASE_URL", "http://localhost:11434/v1")

	// 1. `axle config` defaults to show and recognizes key-less local compat endpoints.
	var out, errBuf bytes.Buffer
	code := executeWithIO(context.Background(), []string{"config", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitOK || errBuf.Len() != 0 {
		t.Fatalf("axle config --json failed: code=%d stderr=%q", code, errBuf.String())
	}
	var view configShowView
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal config view: %v\n%s", err, out.String())
	}
	if view.ConfigFileExists {
		t.Fatalf("expected configFileExists=false for absent file")
	}
	foundCompat := false
	for _, pv := range view.Providers {
		if pv.ID == "compat" {
			foundCompat = true
			if !pv.Configured || pv.BaseURL != "http://localhost:11434/v1" {
				t.Fatalf("expected key-less compat provider configured=true, got %+v", pv)
			}
		}
	}
	if !foundCompat {
		t.Fatalf("expected compat provider in config show view: %+v", view.Providers)
	}

	// 2. `axle config bogusword` rejects unknown subcommands instead of silently running show.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"config", "bogusword"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage for axle config bogusword, code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// 2b. `axle -p hi extra` rejects conflicting positional args with -p.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"-p", "hi", "extra"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage for -p combined with positional args, code=%d stderr=%q", code, errBuf.String())
	}

	// 2c. Positional prompt arguments activate headless mode instead of failing with Cobra unknown command.
	t.Setenv("AXLE_COMPAT_BASE_URL", "")
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"hello", "world"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage || !strings.Contains(errBuf.String(), "no LLM provider configured") {
		t.Fatalf("expected positional prompt to enter headless mode (missing provider error), code=%d stderr=%q", code, errBuf.String())
	}
	t.Setenv("AXLE_COMPAT_BASE_URL", "http://localhost:11434/v1")

	// 2d. `axle config set-model` rejects malformed model IDs without llm/model slash.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"config", "set-model", "just-a-name"}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage || !strings.Contains(errBuf.String(), "llm/model") {
		t.Fatalf("expected llm/model validation error, code=%d stderr=%q", code, errBuf.String())
	}

	// 3. `axle mcp add` rejects malformed --header / --env and conflicting --url + stdio command.
	for _, args := range [][]string{
		{"mcp", "add", "docs", "--url", "https://mcp.example.com", "--header", "Authorization: Bearer tok"},
		{"mcp", "add", "fs", "--env", "NO_EQUALS", "--", "npx", "server"},
		{"mcp", "add", "both", "--url", "https://mcp.example.com", "--", "npx", "server"},
	} {
		out.Reset()
		errBuf.Reset()
		if c := executeWithIO(context.Background(), args, strings.NewReader(""), &out, &errBuf); c != ExitUsage {
			t.Fatalf("expected ExitUsage for %v, got code=%d stderr=%q", args, c, errBuf.String())
		}
	}

	// 4. `axle skills list --cwd /nonexistent` fails fast instead of silently returning empty.
	out.Reset()
	errBuf.Reset()
	code = executeWithIO(context.Background(), []string{"skills", "list", "--cwd", filepath.Join(t.TempDir(), "missing")}, strings.NewReader(""), &out, &errBuf)
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage for missing --cwd on skills list, got code=%d stderr=%q", code, errBuf.String())
	}

	// 5. Conflicting root session flags fail fast.
	for _, args := range [][]string{
		{"-p", "hi", "--no-session", "-c"},
		{"-p", "hi", "--no-session", "--session-id", "abc"},
		{"-p", "hi", "-c", "--fork", "abc"},
	} {
		out.Reset()
		errBuf.Reset()
		if c := executeWithIO(context.Background(), args, strings.NewReader(""), &out, &errBuf); c != ExitUsage {
			t.Fatalf("expected ExitUsage for conflicting session flags %v, got code=%d stderr=%q", args, c, errBuf.String())
		}
	}

	// 6. Removed subcommands are no longer registered.
	root := NewRootCmd()
	for _, removed := range []string{"prompt", "version"} {
		for _, sub := range root.Commands() {
			if sub.Name() == removed {
				t.Fatalf("removed top-level command %q should not be registered", removed)
			}
		}
	}
	for _, sub := range root.Commands() {
		if sub.Name() == "mcp" && len(sub.Commands()) != 4 {
			t.Fatalf("expected exactly 4 mcp subcommands (list/add/remove/status), got %d", len(sub.Commands()))
		}
		if sub.Name() == "sessions" {
			for _, ss := range sub.Commands() {
				if ss.Name() == "repair" {
					t.Fatalf("sessions repair should be removed")
				}
			}
		}
	}
}

func TestResolveHeadlessPromptCombinations(t *testing.T) {
	// 1. Classic Unix pipe: git diff | axle -p "Review this diff"
	got, err := resolveHeadlessPrompt("Review this diff", true, nil, strings.NewReader("diff --git a/x b/x\n"), false)
	if err != nil || got != "Review this diff\n\ndiff --git a/x b/x" {
		t.Fatalf("pipe + -p = %q, err=%v", got, err)
	}

	// 2. Subprocess with empty /dev/null stdin + -p
	got, err = resolveHeadlessPrompt("Summarize repo", true, nil, strings.NewReader(""), false)
	if err != nil || got != "Summarize repo" {
		t.Fatalf("empty stdin + -p = %q, err=%v", got, err)
	}

	// 3. Stdin-only via pipe or -p -
	got, err = resolveHeadlessPrompt("-", true, nil, strings.NewReader("hello from stdin\n"), false)
	if err != nil || got != "hello from stdin" {
		t.Fatalf("-p - = %q, err=%v", got, err)
	}
	got, err = resolveHeadlessPrompt("", false, nil, strings.NewReader("piped only\n"), false)
	if err != nil || got != "piped only" {
		t.Fatalf("piped only = %q, err=%v", got, err)
	}

	// 4. Positional args with TTY stdin
	got, err = resolveHeadlessPrompt("", false, []string{"explain", "loop.go"}, nil, true)
	if err != nil || got != "explain loop.go" {
		t.Fatalf("positional args = %q, err=%v", got, err)
	}
}

func TestLoadAndRunOutputSchemaValidation(t *testing.T) {
	// Inline JSON schema
	raw, resolved, err := loadOutputSchema(`{"type":"object","properties":{"status":{"type":"string","enum":["ok","fail"]},"count":{"type":"integer"}},"required":["status","count"]}`)
	if err != nil || len(raw) == 0 || resolved == nil {
		t.Fatalf("loadOutputSchema inline failed: err=%v", err)
	}

	// File path schema (including @prefix)
	schemaFile := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(schemaFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadOutputSchema("@" + schemaFile); err != nil {
		t.Fatalf("loadOutputSchema @file failed: %v", err)
	}

	// Invalid JSON fails fast
	if _, _, err := loadOutputSchema(`{not-json`); err == nil {
		t.Fatal("expected error for invalid schema JSON")
	}

	// Verify schema validation triggers automatic repair turn.
	prov := &headlessMockProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: `{"status":"bad","count":1}`}, {Type: runtime.ModelEventDone, StopReason: "stop"}},
			{{Type: runtime.ModelEventTextDelta, Delta: `{"status":"ok","count":3}`}, {Type: runtime.ModelEventDone, StopReason: "stop"}},
		},
	}
	var stdout, stderr bytes.Buffer
	sink := newHeadlessTextSinkTo(&stdout, &stderr, 0, "")
	sink.SetSuppressStdout(true)

	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: store.NewMemoryStore()},
		Sinks:     []runtime.EventSink{sink},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	typed, err := runHeadlessWithSchema(context.Background(), ag, axle.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("check")},
		NoPersist: true,
	}, raw, resolved)
	if err != nil {
		t.Fatalf("runHeadlessWithSchema: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("suppressed text sink must not write raw attempts to stdout, got %q", stdout.String())
	}
	if strings.TrimSpace(typed.Raw) != `{"status":"ok","count":3}` {
		t.Fatalf("unexpected validated output: %q", typed.Raw)
	}
}

func TestHeadlessFlagValidationErrors(t *testing.T) {
	cases := [][]string{
		{"-p", "hi", "--permission-mode", "bogus"},
		{"-p", "hi", "--cwd", t.TempDir(), "--no-workspace"},
		{"-p", "hi", "--system-prompt", "a", "--system-prompt-file", "b.txt"},
		{"-p", "hi", "--output-schema", "{invalid"},
	}
	for _, args := range cases {
		cmd := NewRootCmd()
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(context.Background()); err == nil {
			t.Fatalf("expected error for args %v, got nil", args)
		}
	}
}

type headlessMockProvider struct {
	turns [][]runtime.ModelEvent
	idx   int
}

func (p *headlessMockProvider) ID() string { return "mock" }
func (p *headlessMockProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *headlessMockProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &headlessMockStream{evs: evs}, nil
}

type headlessMockStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *headlessMockStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *headlessMockStream) Close() error { return nil }

func TestCLIReasoningFlagDefaultAndValidation(t *testing.T) {
	cmd := NewRootCmd()
	if got := cmd.Flags().Lookup("reasoning").DefValue; got != "medium" {
		t.Fatalf("--reasoning default = %q, want medium", got)
	}

	t.Setenv("AXLE_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	cmd2 := NewRootCmd()
	cmd2.SetArgs([]string{"-p", "hi", "--reasoning", "off"})
	err := cmd2.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid --reasoning") {
		t.Fatalf("expected invalid --reasoning error for legacy value, got %v", err)
	}
}

func TestCLIMaxDurationFlagAndTimeoutAlias(t *testing.T) {
	cmd := NewRootCmd()
	maxDuration := cmd.Flags().Lookup("max-duration")
	if maxDuration == nil {
		t.Fatal("missing --max-duration")
	}
	timeout := cmd.Flags().Lookup("timeout")
	if timeout == nil || !timeout.Hidden {
		t.Fatal("expected hidden --timeout alias")
	}
}

func TestCLINoWorkspaceAppliesPermissionMode(t *testing.T) {
	rules := noWorkspaceRules(permission.ModeReadOnly)
	h, err := host.Open(context.Background(), host.Config{
		Config:           axlecfg.Config{DefaultModel: "deepseek/deepseek-flash"},
		DisableWorkspace: true,
		DisableSession:   true,
		Rules:            rules,
	})
	if err != nil {
		t.Fatalf("host.Open: %v", err)
	}
	defer h.Close()
	if got := h.PermissionEngine().Mode(); got != permission.ModeReadOnly {
		t.Fatalf("expected ModeReadOnly with DisableWorkspace=true, got %q", got)
	}
}
