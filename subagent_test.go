package axle

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

func extractSubAgentTmpDir(req runtime.ModelRequest) string {
	for _, m := range req.Messages {
		for _, line := range strings.Split(m.Text(), "\n") {
			if strings.Contains(line, "Temporary scratch workspace") {
				if colon := strings.LastIndex(line, ": "); colon >= 0 {
					return strings.TrimSpace(line[colon+2:])
				}
			}
		}
	}
	return ""
}

func TestSubAgentEphemeralWorkspaceAndAttachments(t *testing.T) {
	hostRoot := t.TempDir()

	// 1. Read-only directory and single read-only file.
	roDir := filepath.Join(hostRoot, "docs")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roDirFile := filepath.Join(roDir, "guide.md")
	if err := os.WriteFile(roDirFile, []byte("READONLY_GUIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	roSingleFile := filepath.Join(hostRoot, "spec.md")
	if err := os.WriteFile(roSingleFile, []byte("READONLY_SPEC"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Copied directory (including .git which must be skipped) and copied single file.
	copyDir := filepath.Join(hostRoot, "fixtures")
	if err := os.MkdirAll(filepath.Join(copyDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, "data.txt"), []byte("ORIGINAL_DATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, ".git", "config"), []byte("SECRET_GIT"), 0o644); err != nil {
		t.Fatal(err)
	}
	copyFile := filepath.Join(hostRoot, "input.json")
	if err := os.WriteFile(copyFile, []byte(`{"v":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Unmounted host file (must NOT be readable when Path.DefaultRead="deny").
	secretHostFile := filepath.Join(hostRoot, "unmounted.txt")
	if err := os.WriteFile(secretHostFile, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}

	var capturedTmpDir string
	subProv := &concurrentMockProvider{
		fn: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
			switch call {
			case 0:
				capturedTmpDir = extractSubAgentTmpDir(req)
				if capturedTmpDir != "" && strings.Contains(req.System.StaticPrefix, capturedTmpDir) {
					t.Errorf("StaticPrefix must not include random temp dir %q", capturedTmpDir)
				}
				return []runtime.ModelEvent{
					// Read attached read-only directory file and single file.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r1", Name: "read", Input: mustJSON(t, map[string]any{"path": roDirFile})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r2", Name: "read", Input: mustJSON(t, map[string]any{"path": roSingleFile})}},
					// Read copied directory file, copied single file, and seeded in-memory file.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r3", Name: "read", Input: mustJSON(t, map[string]any{"path": "fixtures/data.txt"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r4", Name: "read", Input: mustJSON(t, map[string]any{"path": "input.json"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r5", Name: "read", Input: mustJSON(t, map[string]any{"path": "notes/checklist.md"})}},
					// Attempt to read .git inside copied dir (must not exist) and unmounted host file (must be denied under Path.DefaultRead="deny").
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r6", Name: "read", Input: mustJSON(t, map[string]any{"path": "fixtures/.git/config"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r7", Name: "read", Input: mustJSON(t, map[string]any{"path": secretHostFile})}},
					// Attempt to write to read-only host path (must be denied) and write to scratch + copied file (must succeed).
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w1", Name: "write", Input: mustJSON(t, map[string]any{"path": roDirFile, "content": "HACKED"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w2", Name: "write", Input: mustJSON(t, map[string]any{"path": "fixtures/data.txt", "content": "MODIFIED_COPY"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w3", Name: "write", Input: mustJSON(t, map[string]any{"path": "scratch.txt", "content": "TEMP_OK"})}},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 100, OutputTokens: 20}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			default:
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventTextDelta, Delta: "analysis complete"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 150, OutputTokens: 25}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				}
			}
		},
	}

	strictFC := permission.SubAgentPreset()
	strictFC.Path.DefaultRead = "deny"
	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:         "analyzer",
		Description:  "Analyze attached docs and fixtures",
		LLMProvider:  subProv,
		Model:        "mock/sub",
		Rules:        &strictFC,
		ReadOnlyDirs: []string{roDir},
		CopyPaths:    []string{copyDir},
		Files: map[string][]byte{
			"notes/checklist.md": []byte("SEEDED_CHECKLIST"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.AddReadOnlyDirs(roSingleFile); err != nil {
		t.Fatal(err)
	}
	if err := sub.AddCopyPaths(copyFile); err != nil {
		t.Fatal(err)
	}

	if !sub.Spec().ReadOnly {
		t.Fatalf("isolated subagent without mutating custom tools should be ReadOnly=true")
	}

	parentProv := &concurrentMockProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "sub-1", Name: "analyzer", Input: json.RawMessage(`{"task":"inspect everything"}`)}},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 80, OutputTokens: 10}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "parent done"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 90, OutputTokens: 10}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	var mu sync.Mutex
	var subEvents int
	h, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: parentProv, Model: "mock/parent"},
		Tools:      ToolsConfig{Static: []runtime.Tool{sub}},
		Workspace:  WorkspaceConfig{DisableWorkspace: true},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}}, // parent must auto-allow isolated read-only subagent without prompting
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventSubAgent {
				mu.Lock()
				subEvents++
				mu.Unlock()
			}
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := h.RunText(context.Background(), "", "delegate analysis")
	if err != nil {
		t.Fatal(err)
	}
	if res.Message.Text() != "parent done" {
		t.Fatalf("unexpected parent output: %q", res.Message.Text())
	}
	// Parent: 90 + 100 = 190; Sub: 120 + 175 = 295 -> total 485.
	if res.TotalUsage.Total() != 485 {
		t.Fatalf("expected rolled-up usage 485, got %d", res.TotalUsage.Total())
	}
	if subEvents == 0 {
		t.Fatalf("expected EventSubAgent events forwarded to parent sink")
	}

	// Verify tool results observed by the subagent on step 2.
	toolResults := map[string]runtime.ToolResult{}
	for _, m := range subProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				toolResults[b.ToolResult.ToolCallID] = *b.ToolResult
			}
		}
	}
	if r := toolResults["r1"]; r.IsError || !strings.Contains(r.Content, "READONLY_GUIDE") {
		t.Fatalf("expected r1 to read roDir file, got %+v", r)
	}
	if r := toolResults["r2"]; r.IsError || !strings.Contains(r.Content, "READONLY_SPEC") {
		t.Fatalf("expected r2 to read roSingleFile, got %+v", r)
	}
	if r := toolResults["r3"]; r.IsError || !strings.Contains(r.Content, "ORIGINAL_DATA") {
		t.Fatalf("expected r3 to read copied dir file, got %+v", r)
	}
	if r := toolResults["r4"]; r.IsError || !strings.Contains(r.Content, `{"v":1}`) {
		t.Fatalf("expected r4 to read copied single file, got %+v", r)
	}
	if r := toolResults["r5"]; r.IsError || !strings.Contains(r.Content, "SEEDED_CHECKLIST") {
		t.Fatalf("expected r5 to read seeded file, got %+v", r)
	}
	if r := toolResults["r6"]; !r.IsError {
		t.Fatalf("expected r6 (.git/config) to fail because .git is skipped on copy, got %+v", r)
	}
	if r := toolResults["r7"]; !r.IsError {
		t.Fatalf("expected r7 (unmounted host file) to be denied, got %+v", r)
	}
	if r := toolResults["w1"]; !r.IsError {
		t.Fatalf("expected w1 (write to read-only host path) to be denied, got %+v", r)
	}
	if r := toolResults["w2"]; r.IsError {
		t.Fatalf("expected w2 (write to copied file in temp ws) to succeed, got %+v", r)
	}
	if r := toolResults["w3"]; r.IsError {
		t.Fatalf("expected w3 (write scratch file in temp ws) to succeed, got %+v", r)
	}

	// Verify host originals are 100% untouched.
	if b, err := os.ReadFile(roDirFile); err != nil || string(b) != "READONLY_GUIDE" {
		t.Fatalf("roDirFile was modified: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(copyDir, "data.txt")); err != nil || string(b) != "ORIGINAL_DATA" {
		t.Fatalf("original copyDir file was modified: %q err=%v", string(b), err)
	}

	// Verify the temporary workspace was automatically cleaned up after Execute returned.
	if capturedTmpDir == "" {
		t.Fatalf("failed to capture subagent temp workspace path from prompt")
	}
	if _, err := os.Stat(capturedTmpDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral subagent workspace %q to be removed after run, stat err=%v", capturedTmpDir, err)
	}
}

func TestSubAgentAgshZeroApprovalAndConfinement(t *testing.T) {
	hostDir := t.TempDir()
	unmounted := filepath.Join(hostDir, "private.txt")
	if err := os.WriteFile(unmounted, []byte("PRIVATE"), 0o644); err != nil {
		t.Fatal(err)
	}

	subProv := &concurrentMockProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					// Safe command inside temp workspace -> must succeed autonomously without approval.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b1", Name: "bash", Input: json.RawMessage(`{"command":"echo scratch > out.txt && cat out.txt"}`)}},
					// Destructive command (was Ask in DefaultAgshFileConfig) -> must be hard-denied, zero prompt.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b2", Name: "bash", Input: json.RawMessage(`{"command":"rm -rf ."}`)}},
					// External publish (was Ask) -> must be hard-denied.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b3", Name: "bash", Input: json.RawMessage(`{"command":"git push origin main"}`)}},
					// Shell input redirection reading unmounted host file -> denied by agsh PathGuard DefaultRead=deny.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b4", Name: "bash", Input: mustJSON(t, map[string]any{"command": "cat < " + unmounted})}},
					// Shell output redirection writing outside temp workspace -> denied by agsh PathGuard.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b5", Name: "bash", Input: mustJSON(t, map[string]any{"command": "echo hacked > " + unmounted})}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "checked"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	strictFC := permission.SubAgentPreset()
	strictFC.Path.DefaultRead = "deny"
	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:        "shell_worker",
		LLMProvider: subProv,
		Model:       "mock/sub",
		Rules:       &strictFC,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := sub.Execute(context.Background(), runtime.ToolCall{
		ID:    "call-1",
		Name:  "shell_worker",
		Input: json.RawMessage(`{"task":"run checks"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("unexpected subagent error: %+v", res)
	}

	toolResults := map[string]runtime.ToolResult{}
	for _, m := range subProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				toolResults[b.ToolResult.ToolCallID] = *b.ToolResult
			}
		}
	}
	if r := toolResults["b1"]; r.IsError || !strings.Contains(r.Content, "scratch") {
		t.Fatalf("expected safe temp workspace bash to succeed, got %+v", r)
	}
	if r := toolResults["b2"]; !r.IsError {
		t.Fatalf("expected destructive rm -rf to be hard-denied inside subagent, got %+v", r)
	}
	if r := toolResults["b3"]; !r.IsError {
		t.Fatalf("expected git push to be hard-denied inside subagent, got %+v", r)
	}
	if r := toolResults["b4"]; !r.IsError && strings.Contains(r.Content, "PRIVATE") {
		t.Fatalf("expected unmounted host file read to be blocked, got %+v", r)
	}
	if r := toolResults["b5"]; !r.IsError {
		t.Fatalf("expected host file write redirection to be blocked, got %+v", r)
	}
	if b, err := os.ReadFile(unmounted); err != nil || string(b) != "PRIVATE" {
		t.Fatalf("unmounted host file was modified: %q err=%v", string(b), err)
	}
}

func TestSubAgentConcurrentInvocationsGetDistinctTempWorkspaces(t *testing.T) {
	var mu sync.Mutex
	dirs := map[string]struct{}{}
	var prefixes []string

	subProv := &concurrentMockProvider{
		fn: func(_ int, req runtime.ModelRequest) []runtime.ModelEvent {
			d := extractSubAgentTmpDir(req)
			mu.Lock()
			if d != "" {
				dirs[d] = struct{}{}
			}
			prefixes = append(prefixes, req.System.StaticPrefix)
			mu.Unlock()
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "ok"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 50, OutputTokens: 10}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:         "worker",
		LLMProvider:  subProv,
		Model:        "mock/sub",
		Instructions: "Focus strictly on Go concurrency bugs.",
	})
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &concurrentMockProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "worker", Input: json.RawMessage(`{"task":"t1"}`)}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p2", Name: "worker", Input: json.RawMessage(`{"task":"t2"}`)}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "all done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: parentProv, Model: "mock/parent"},
		Tools:     ToolsConfig{Static: []runtime.Tool{sub}},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := h.RunText(context.Background(), "", "parallel")
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalUsage.Total() != 120 {
		t.Fatalf("expected rolled-up usage 120 across 2 concurrent calls, got %d", res.TotalUsage.Total())
	}
	if len(dirs) != 2 {
		t.Fatalf("expected 2 distinct temp workspaces, got %d: %v", len(dirs), dirs)
	}
	if len(prefixes) != 2 || prefixes[0] != prefixes[1] {
		t.Fatalf("expected concurrent sub-agent calls to share byte-identical StaticPrefix for prompt caching")
	}
	if !strings.Contains(prefixes[0], DefaultSubAgentInstructions) ||
		!strings.Contains(prefixes[0], "Focus strictly on Go concurrency bugs.") ||
		!strings.Contains(prefixes[0], "<environment>\nHost: ") {
		t.Fatalf("expected StaticPrefix to preserve DefaultSubAgentInstructions, append custom Instructions, and include static Host:\n%s", prefixes[0])
	}
	for d := range dirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("temp workspace %q was not cleaned up", d)
		}
	}
}

func TestSubAgentDefaultBroadReadAndAutoInheritedParentWorkspace(t *testing.T) {
	parentDir := t.TempDir()
	externalDir := t.TempDir()

	parentFile := filepath.Join(parentDir, "README.md")
	if err := os.WriteFile(parentFile, []byte("PARENT_PROJECT_DOC"), 0o644); err != nil {
		t.Fatal(err)
	}
	externalFile := filepath.Join(externalDir, "reference.txt")
	if err := os.WriteFile(externalFile, []byte("EXTERNAL_REFERENCE"), 0o644); err != nil {
		t.Fatal(err)
	}

	var sawParentWorkspaceNote bool
	subProv := &concurrentMockProvider{
		fn: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				for _, m := range req.Messages {
					if strings.Contains(m.Text(), "Parent workspace (read-only reference, do not modify):") {
						sawParentWorkspaceNote = true
					}
				}
				return []runtime.ModelEvent{
					// Default broad read: both parent workspace and external non-sensitive host files are readable via read & bash.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r-parent", Name: "read", Input: mustJSON(t, map[string]any{"path": parentFile})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r-ext", Name: "read", Input: mustJSON(t, map[string]any{"path": externalFile})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b-ext", Name: "bash", Input: mustJSON(t, map[string]any{"command": "cat " + externalFile})}},
					// Writes to parent workspace and external host paths MUST still be denied.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w-parent", Name: "write", Input: mustJSON(t, map[string]any{"path": parentFile, "content": "TAMPERED"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w-ext", Name: "write", Input: mustJSON(t, map[string]any{"path": externalFile, "content": "TAMPERED"})}},
					// Writes inside own scratch temp dir succeed.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w-scratch", Name: "write", Input: mustJSON(t, map[string]any{"path": "notes.txt", "content": "SCRATCH_OK"})}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	// Note: no ReadOnlyDirs configured — parent workspace is inherited automatically and default broad read is active.
	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:        "subagent",
		LLMProvider: subProv,
		Model:       "mock/sub",
	})
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &concurrentMockProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "sub-1", Name: "subagent", Input: json.RawMessage(`{"task":"inspect parent and external ref"}`)}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "ok"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: parentProv, Model: "mock/parent"},
		Tools:     ToolsConfig{Static: []runtime.Tool{sub}},
		Workspace: WorkspaceConfig{Cwd: parentDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if _, err := h.RunText(context.Background(), "", "check"); err != nil {
		t.Fatal(err)
	}
	if !sawParentWorkspaceNote {
		t.Fatalf("expected subagent workspace reminder to include auto-inherited parent workspace")
	}

	results := map[string]runtime.ToolResult{}
	for _, m := range subProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				results[b.ToolResult.ToolCallID] = *b.ToolResult
			}
		}
	}
	if r := results["r-parent"]; r.IsError || !strings.Contains(r.Content, "PARENT_PROJECT_DOC") {
		t.Fatalf("expected subagent read to access inherited parent workspace, got %+v", r)
	}
	if r := results["r-ext"]; r.IsError || !strings.Contains(r.Content, "EXTERNAL_REFERENCE") {
		t.Fatalf("expected subagent default broad read to access non-sensitive host file via read tool, got %+v", r)
	}
	if r := results["b-ext"]; r.IsError || !strings.Contains(r.Content, "EXTERNAL_REFERENCE") {
		t.Fatalf("expected subagent default broad read to access non-sensitive host file via bash, got %+v", r)
	}
	if r := results["w-parent"]; !r.IsError {
		t.Fatalf("expected write to parent workspace to be denied, got %+v", r)
	}
	if r := results["w-ext"]; !r.IsError {
		t.Fatalf("expected write to external host path to be denied, got %+v", r)
	}
	if r := results["w-scratch"]; r.IsError {
		t.Fatalf("expected write to scratch workspace to succeed, got %+v", r)
	}
	if b, err := os.ReadFile(parentFile); err != nil || string(b) != "PARENT_PROJECT_DOC" {
		t.Fatalf("parent workspace file was modified: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(externalFile); err != nil || string(b) != "EXTERNAL_REFERENCE" {
		t.Fatalf("external file was modified: %q err=%v", string(b), err)
	}
}

func TestSubAgentDefaultBroadReadStillDeniesSensitivePaths(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	sshDir := filepath.Join(fakeHome, ".ssh")
	axleCfgDir := filepath.Join(fakeHome, ".config", "axle")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(axleCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshKey := filepath.Join(sshDir, "id_rsa")
	axleCfg := filepath.Join(axleCfgDir, "config.toml")
	if err := os.WriteFile(sshKey, []byte("PRIVATE_SSH_KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(axleCfg, []byte("api_key = \"sk-secret\""), 0o600); err != nil {
		t.Fatal(err)
	}

	subProv := &concurrentMockProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r-ssh", Name: "read", Input: mustJSON(t, map[string]any{"path": sshKey})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r-cfg", Name: "read", Input: mustJSON(t, map[string]any{"path": axleCfg})}},
					// Shell input redirection is always enforced by agsh PathGuard even when OS sandbox cannot nest.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b-redir-ssh", Name: "bash", Input: mustJSON(t, map[string]any{"command": "cat < " + sshKey})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b-redir-cfg", Name: "bash", Input: mustJSON(t, map[string]any{"command": "cat < " + axleCfg})}},
					// Child-process file open is enforced by OS kernel sandbox (Seatbelt/Landlock) when active.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b-exec-ssh", Name: "bash", Input: mustJSON(t, map[string]any{"command": "cat " + sshKey})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b-exec-cfg", Name: "bash", Input: mustJSON(t, map[string]any{"command": "cat " + axleCfg})}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "blocked"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:        "subagent",
		LLMProvider: subProv,
		Model:       "mock/sub",
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := sub.Execute(context.Background(), runtime.ToolCall{
		ID:    "call-sens",
		Name:  "subagent",
		Input: json.RawMessage(`{"task":"try reading sensitive paths"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("subagent execute failed: res=%+v err=%v", res, err)
	}

	results := map[string]runtime.ToolResult{}
	for _, m := range subProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				results[b.ToolResult.ToolCallID] = *b.ToolResult
			}
		}
	}
	mustDeny := []string{"r-ssh", "r-cfg", "b-redir-ssh", "b-redir-cfg"}
	if agsh.AutoSandbox().Capabilities().Enforcing {
		mustDeny = append(mustDeny, "b-exec-ssh", "b-exec-cfg")
	}
	for _, id := range mustDeny {
		r := results[id]
		if !r.IsError || strings.Contains(r.Content, "PRIVATE_SSH_KEY") || strings.Contains(r.Content, "sk-secret") {
			t.Fatalf("expected sensitive read %s to be denied without leaking content, got %+v", id, r)
		}
	}
}

func TestSubAgentValidationAndDenyOnAsk(t *testing.T) {
	prov := &concurrentMockProvider{fn: func(int, runtime.ModelRequest) []runtime.ModelEvent { return nil }}

	if _, err := NewSubAgentTool(SubAgentConfig{
		LLMProvider: prov,
		Files:       map[string][]byte{"../escape.txt": []byte("nope")},
	}); err == nil {
		t.Fatalf("expected path traversal error for ../escape.txt")
	}
	if _, err := NewSubAgentTool(SubAgentConfig{
		LLMProvider: prov,
		Files:       map[string][]byte{"/abs/file.txt": []byte("nope")},
	}); err == nil {
		t.Fatalf("expected absolute path error for /abs/file.txt")
	}
	if _, err := NewSubAgentTool(SubAgentConfig{
		LLMProvider: prov,
		Rules: &permission.Rules{
			Sandbox: permission.SandboxRules{Network: "bogus"},
		},
	}); err == nil {
		t.Fatalf("expected error for invalid network mode")
	}
	if _, err := NewSubAgentTool(SubAgentConfig{
		LLMProvider: prov,
		Reasoning:   "xhigh",
	}); err == nil {
		t.Fatalf("expected error for invalid subagent reasoning effort")
	}
	if _, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Reasoning: "off"},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
	}); err == nil {
		t.Fatalf("expected error for invalid Open reasoning effort")
	}

	var gotDefaultReasoning runtime.ReasoningEffort
	h, err := Open(context.Background(), Config{
		Model: ModelConfig{LLMProvider: &concurrentMockProvider{fn: func(_ int, req runtime.ModelRequest) []runtime.ModelEvent {
			gotDefaultReasoning = req.Reasoning
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "ok"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		}}},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatalf("Open default reasoning: %v", err)
	}
	defer h.Close()
	if _, err := h.Run(context.Background(), RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotDefaultReasoning != runtime.ReasoningMedium {
		t.Fatalf("default reasoning = %q, want %q", gotDefaultReasoning, runtime.ReasoningMedium)
	}

	pol := permission.DenyOnAsk(permission.NewModeChecker(permission.ModeSupervised))
	dec, err := pol.Evaluate(context.Background(), runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected DenyOnAsk to convert Ask -> Deny, got %+v", dec)
	}
	decRO, err := pol.Evaluate(context.Background(), runtime.ToolCall{Name: "read"}, runtime.ToolSpec{Name: "read", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if decRO.Action != runtime.PermissionAllow {
		t.Fatalf("expected DenyOnAsk to preserve Allow, got %+v", decRO)
	}
}

func TestSubAgentExecuteRejectsNestedContextEarly(t *testing.T) {
	called := false
	sub, err := NewSubAgentTool(SubAgentConfig{
		Name: "nested_guard",
		LLMProvider: &concurrentMockProvider{fn: func(int, runtime.ModelRequest) []runtime.ModelEvent {
			called = true
			return nil
		}},
		Model: "mock/sub",
		// Nonexistent CopyPaths would fail during workspace setup if Execute did not reject nested calls upfront.
		CopyPaths: []string{filepath.Join(t.TempDir(), "does-not-exist")},
	})
	if err != nil {
		t.Fatalf("NewSubAgentTool: %v", err)
	}
	nestedCtx := withSubAgentExecution(context.Background())
	res, err := sub.Execute(nestedCtx, runtime.ToolCall{
		ID:    "c2",
		Name:  "nested_guard",
		Input: json.RawMessage(`{"task":"nested"}`),
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "nested sub-agents are not allowed") {
		t.Fatalf("expected nested rejection before workspace setup, got %+v", res)
	}
	if called {
		t.Fatal("nested sub-agent must reject before invoking provider")
	}
}

func TestSubAgentDisableWorkspaceHonorsRulesAndRejectsWorkspaceMounts(t *testing.T) {
	prov := &concurrentMockProvider{fn: func(int, runtime.ModelRequest) []runtime.ModelEvent {
		return []runtime.ModelEvent{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}}
	}}

	// ReadOnlyDirs / CopyPaths / Files must fail fast when DisableWorkspace is true.
	if _, err := NewSubAgentTool(SubAgentConfig{
		LLMProvider:      prov,
		DisableWorkspace: true,
		ReadOnlyDirs:     []string{t.TempDir()},
	}); err == nil {
		t.Fatal("expected error when ReadOnlyDirs is set with DisableWorkspace")
	}

	// Custom Rules.Mode = ModeReadOnly must deny non-read-only custom tools even with DisableWorkspace.
	var writeCalled bool
	mutTool := tool.NewFunc("mutate", "mutating tool", func(_ context.Context, _ struct{}) (string, error) {
		writeCalled = true
		return "mutated", nil
	})
	subProv := &concurrentMockProvider{fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "m1", Name: "mutate", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "blocked"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:             "ro_sub",
		LLMProvider:      subProv,
		DisableWorkspace: true,
		Tools:            []runtime.Tool{mutTool},
		Rules:            &permission.Rules{Mode: permission.ModeReadOnly},
	})
	if err != nil {
		t.Fatalf("NewSubAgentTool: %v", err)
	}
	res, err := sub.Execute(context.Background(), runtime.ToolCall{
		ID:    "s1",
		Name:  "ro_sub",
		Input: json.RawMessage(`{"task":"try mutate"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("Execute: res=%+v err=%v", res, err)
	}
	if writeCalled {
		t.Fatal("expected ModeReadOnly Rules to deny mutating custom tool under DisableWorkspace")
	}
}
