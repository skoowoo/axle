package axle

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/tool/dispatch"
	"github.com/skoowoo/axle/workspace"
)

type stubProvider struct {
	turns [][]runtime.ModelEvent
	idx   int
}

func (p *stubProvider) ID() string { return "stub" }
func (p *stubProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *stubProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &stubStream{evs: evs}, nil
}

type stubStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *stubStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *stubStream) Close() error { return nil }

func TestRootBackboneWithDirectSubsystemPackages(t *testing.T) {
	type lookupIn struct {
		Key string `json:"key"`
	}
	type Report struct {
		Status string `json:"status"`
		Value  string `json:"value"`
	}

	lookupTool := tool.NewFunc(
		"lookup",
		"Look up a key",
		func(ctx context.Context, in lookupIn) (string, error) {
			info, ok := runtime.RunInfoFromContext(ctx)
			if !ok || info.SessionID == "" {
				t.Errorf("expected RunInfo in tool context")
			}
			return "val:" + in.Key, nil
		},
		tool.WithReadOnly(),
	)

	prov := &stubProvider{
		turns: [][]runtime.ModelEvent{
			{
				{
					Type: runtime.ModelEventToolCall,
					ToolCall: &runtime.ToolCall{
						ID:    "c1",
						Name:  "lookup",
						Input: json.RawMessage(`{"key":"alpha"}`),
					},
				},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: `{"status":"ok","value":"val:alpha"}`},
				{Type: runtime.ModelEventDone, StopReason: "stop"},
			},
		},
	}

	var sawEnd bool
	h, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: prov, Model: "stub/test"},
		Tools:      ToolsConfig{Static: []runtime.Tool{lookupTool}},
		Workspace:  WorkspaceConfig{DisableWorkspace: true},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}},
		Policies:   PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(8))},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventRunEnd && ev.StopReason == runtime.StopEndTurn {
				sawEnd = true
			}
		})},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	out, err := RunTyped[Report](context.Background(), h, runtime.RunInput{
		SessionID: "facade-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("lookup alpha")},
	})
	if err != nil {
		t.Fatalf("RunTyped: %v", err)
	}
	if out.Value.Status != "ok" || out.Value.Value != "val:alpha" {
		t.Fatalf("unexpected typed report: %+v", out.Value)
	}
	if !sawEnd {
		t.Fatal("expected EventRunEnd with StopEndTurn")
	}
}

type scriptedStream struct {
	events []runtime.ModelEvent
	idx    int
}

func (s *scriptedStream) Next() (runtime.ModelEvent, error) {
	if s.idx >= len(s.events) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *scriptedStream) Close() error { return nil }

type scriptedProvider struct {
	last runtime.ModelRequest
	next func(call int, req runtime.ModelRequest) []runtime.ModelEvent
	n    int
}

func (p *scriptedProvider) ID() string { return "mock" }

func (p *scriptedProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.last = req
	call := p.n
	p.n++
	return &scriptedStream{events: p.next(call, req)}, nil
}

func (p *scriptedProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}

type staticSkills []skill.Meta

func (s staticSkills) List(context.Context) ([]skill.Meta, error) { return s, nil }

func (s staticSkills) ReadSkill(_ context.Context, name, _ string) (string, error) {
	for _, sk := range s {
		if sk.Name == name {
			return sk.Description, nil
		}
	}
	return "", skill.ErrSkillNotFound
}

func TestOpenUsesHostSkillSource(t *testing.T) {
	cwd := t.TempDir()
	skillDir := t.TempDir()
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("---\nname: host-skill\ndescription: from host\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(int, runtime.ModelRequest) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Skills:     SkillsConfig{Sources: []skill.Source{staticSkills{{Name: "host-skill", Description: "from host", Path: skillPath}}}},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("hi")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prov.last.System.StaticPrefix, "host-skill") || !strings.Contains(prov.last.System.StaticPrefix, "from host") {
		t.Fatalf("prompt missing host skill catalog entry:\n%s", prov.last.System.StaticPrefix)
	}
}

func TestOpenDoesNotScanHomeSkillsByDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skillDir := filepath.Join(home, ".agents", "skills", "home-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("---\nname: home-skill\ndescription: hidden\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(int, runtime.ModelRequest) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace:  WorkspaceConfig{Cwd: t.TempDir()},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("hi")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prov.last.System.StaticPrefix, "home-skill") {
		t.Fatalf("default Open scanned home skills:\n%s", prov.last.System.StaticPrefix)
	}
}

func TestOpenAllowsSkillSourcePathsOutsideCwd(t *testing.T) {
	cwd := t.TempDir()
	skillDir := t.TempDir()
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("skill-body"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			input, _ := json.Marshal(map[string]string{"path": skillPath})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r1", Name: "read", Input: input}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "read"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Skills:     SkillsConfig{Sources: []skill.Source{staticSkills{{Name: "outside", Description: "outside cwd", Path: skillPath}}}},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("read skill")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, msg := range lastToolResults(prov.last) {
		if strings.Contains(msg, "skill-body") {
			found = true
		}
		if strings.Contains(msg, "outside allowed workspace") {
			t.Fatalf("skill path was blocked: %s", msg)
		}
	}
	if !found {
		t.Fatalf("expected skill body in tool results, last request = %+v", prov.last.Messages)
	}
}

func TestOpenPolicyDenyReadBlocksBothReadAndBash(t *testing.T) {
	cwd := t.TempDir()
	secret := filepath.Join(cwd, "secret.txt")
	if err := os.WriteFile(secret, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	publicNote := filepath.Join(outside, "note.txt")
	if err := os.WriteFile(publicNote, []byte("public-outside-ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			readOut, _ := json.Marshal(map[string]string{"path": publicNote})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "r1", Name: "read", Input: json.RawMessage(`{"path":"secret.txt"}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "b1", Name: "bash", Input: json.RawMessage(`{"command":"cat < secret.txt"}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "r2", Name: "read", Input: readOut,
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "done"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{
			Rules: &permission.Rules{
				Mode: permission.ModePermissive,
				Path: permission.PathRules{
					DenyRead: []string{"secret.txt"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("read secret and outside note")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	results := lastToolResults(prov.last)
	if len(results) != 3 {
		t.Fatalf("expected 3 tool results, got %v", results)
	}
	if strings.Contains(results[0], "nope") || !strings.Contains(strings.ToLower(results[0]), "deny") {
		t.Fatalf("expected read tool blocked on secret.txt, got %q", results[0])
	}
	if strings.Contains(results[1], "nope") || !strings.Contains(strings.ToLower(results[1]), "deny") {
		t.Fatalf("expected bash redirect blocked on secret.txt, got %q", results[1])
	}
	// Main agent read tool is aligned with DefaultRead=allow for non-sensitive outside files.
	if !strings.Contains(results[2], "public-outside-ok") {
		t.Fatalf("expected read tool aligned with DefaultRead=allow for non-sensitive outside file, got %q", results[2])
	}
}

func TestOpenSkillDirIsReadOnlyAndProjectContextCanBeDisabled(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("secret repo rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := t.TempDir()
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("original-skill"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			input, _ := json.Marshal(map[string]string{"path": skillPath, "content": "hacked"})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w1", Name: "write", Input: input}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "done"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	rt, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Prompt:     PromptConfig{ProjectContext: prompt.NoProjectContext()},
		Skills:     SkillsConfig{Sources: []skill.Source{staticSkills{{Name: "ext", Description: "ext", Path: skillPath}}}},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
		Policies:   PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(5))},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("try overwrite skill")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prov.last.System.StaticPrefix, "secret repo rule") {
		t.Fatalf("NoProjectContext did not suppress AGENTS.md:\n%s", prov.last.System.StaticPrefix)
	}
	got, _ := os.ReadFile(skillPath)
	if string(got) != "original-skill" {
		t.Fatalf("skill file was overwritten despite read-only mount: %q", string(got))
	}
}

func TestOpenDisableWorkspaceDoesNotCreateTempDirOrBuiltins(t *testing.T) {
	prov := &scriptedProvider{next: func(int, runtime.ModelRequest) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Prompt:    PromptConfig{Instructions: "Pure business agent."},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if h.Cwd() != "" {
		t.Fatalf("expected empty Cwd with DisableWorkspace, got %q", h.Cwd())
	}
	if _, err := h.RunText(context.Background(), "", "hi"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prov.last.System.StaticPrefix, "<environment>") || strings.Contains(prov.last.System.StaticPrefix, "<tools>") {
		t.Fatalf("DisableWorkspace without Cwd should not inject environment or tools:\n%s", prov.last.System.StaticPrefix)
	}

	// Explicitly passing Cwd still injects <environment> even when workspace tools are disabled.
	customCwd := t.TempDir()
	h2, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Prompt:    PromptConfig{Instructions: "Custom workspace agent."},
		Workspace: WorkspaceConfig{Cwd: customCwd, DisableWorkspace: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()

	if _, err := h2.RunText(context.Background(), "", "hi"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prov.last.System.StaticPrefix, customCwd) || strings.Contains(prov.last.System.StaticPrefix, "<tools>") {
		t.Fatalf("explicit Cwd with DisableWorkspace should inject only environment:\n%s", prov.last.System.StaticPrefix)
	}
}

func lastToolResults(req runtime.ModelRequest) []string {
	var out []string
	for _, msg := range req.Messages {
		for _, b := range msg.Blocks {
			if b.Type == runtime.BlockToolResult && b.ToolResult != nil {
				out = append(out, b.ToolResult.Content)
			}
		}
	}
	return out
}

func TestOpenUsesAgshShellBackendByDefault(t *testing.T) {
	cwd := t.TempDir()
	var toolOutput string

	prov := &scriptedProvider{next: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			input, _ := json.Marshal(map[string]string{"command": `printenv AGSH`})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b1", Name: "bash", Input: input}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		for _, m := range req.Messages {
			for _, blk := range m.Blocks {
				if blk.Type == runtime.BlockToolResult && blk.ToolResult != nil && blk.ToolResult.ToolCallID == "b1" {
					toolOutput = blk.ToolResult.Content
				}
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "done"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	rt, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeReadOnly}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("check shell")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(toolOutput) != "1" {
		t.Fatalf("expected default bash backend to be agsh (AGSH=1), got %q", toolOutput)
	}
}

func TestOpenDelegatesPostExpansionApprovalToAgsh(t *testing.T) {
	cwd := t.TempDir()
	var approvedCmds []string

	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			// Dynamic expansion + compound script: `echo hi` is read-only (no prompt),
			// while `$CMD created.txt` expands to `touch created.txt` inside agsh
			// before invoking axle's bridged Approver.
			input, _ := json.Marshal(map[string]string{"command": `echo hi && CMD=touch; $CMD created.txt`})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "d1", Name: "bash", Input: input}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "done"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	rt, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{
			Rules: &permission.Rules{Mode: permission.ModeSupervised},
			Approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
				approvedCmds = append(approvedCmds, permission.ExtractBashCommand(call.Input))
				return true, nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("create file")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	if len(approvedCmds) != 1 || approvedCmds[0] != "touch created.txt" {
		t.Fatalf("expected agsh to request approval for expanded 'touch created.txt', got %v", approvedCmds)
	}
	if _, err := os.Stat(filepath.Join(cwd, "created.txt")); err != nil {
		t.Fatalf("created.txt should have been created after approval: %v", err)
	}
}

func TestOpenDefaultBaselineAllowsWorkspaceWriteAndPromptsOnceOnDestructive(t *testing.T) {
	cwd := t.TempDir()
	var prompts int

	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		switch call {
		case 0:
			input, _ := json.Marshal(map[string]string{"command": `touch scratch.txt`})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b1", Name: "bash", Input: input}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		case 1:
			input, _ := json.Marshal(map[string]string{"command": `rm -rf scratch.txt`})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b2", Name: "bash", Input: input}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		default:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		}
	}}

	// When PermissionMode and Workspace.Shell are omitted, Open applies axle's unified
	// 8/10 agsh baseline: normal workspace writes run autonomously, while destructive
	// operations (rm -rf) prompt exactly once via the bridged Approver.
	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{
			Approver: runtime.ApproverFunc(func(_ context.Context, _ runtime.ToolCall, _ string) (bool, error) {
				prompts++
				return true, nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if _, err := h.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("create and remove")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	}); err != nil {
		t.Fatal(err)
	}
	if prompts != 1 {
		t.Fatalf("expected 0 prompts for touch and 1 prompt for rm -rf, got %d", prompts)
	}
	if _, err := os.Stat(filepath.Join(cwd, "scratch.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected scratch.txt removed after approval, stat err=%v", err)
	}
}

func TestOpenEmptyCwdCreatesAndCleansUpIsolatedTempWorkspace(t *testing.T) {
	procCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "w1",
					Name:  "write",
					Input: json.RawMessage(`{"path":"note.txt","content":"hello temp"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "written"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	h, err := Open(context.Background(), Config{
		Model: ModelConfig{LLMProvider: prov, Model: "mock/test"},
	})
	if err != nil {
		t.Fatal(err)
	}

	tmpDir := h.Cwd()
	if tmpDir == "" || tmpDir == procCwd {
		t.Fatalf("expected isolated temp workspace distinct from process cwd %q, got %q", procCwd, tmpDir)
	}
	res, err := h.RunText(context.Background(), "s1", "write note")
	if err != nil {
		t.Fatal(err)
	}
	if res.Message.Text() != "written" {
		t.Fatalf("unexpected text: %q", res.Message.Text())
	}
	data, err := os.ReadFile(filepath.Join(tmpDir, "note.txt"))
	if err != nil || string(data) != "hello temp" {
		t.Fatalf("expected note.txt inside temp workspace, got data=%q err=%v", string(data), err)
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("expected temp workspace %q cleaned up after Close, stat err=%v", tmpDir, err)
	}
}

func TestSetPermissionModeSyncsPermissionEngine(t *testing.T) {
	cwd := t.TempDir()
	fc, _ := permission.Preset(permission.ModeStandard)
	h, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: &scriptedProvider{}, Model: "mock/test"},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &fc},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	eng := h.PermissionEngine()
	if eng == nil {
		t.Fatal("expected live policy engine")
	}
	if err := h.SetPermissionMode(permission.ModeReadOnly); err != nil {
		t.Fatalf("SetPermissionMode(readonly): %v", err)
	}
	if !eng.IsReadOnly() || eng.DefaultCommand() != runtime.PermissionDeny || eng.DefaultWrite() != runtime.PermissionDeny {
		t.Fatalf("readonly defaults = (%v, %v, ro=%v), want (deny, deny, true)", eng.DefaultCommand(), eng.DefaultWrite(), eng.IsReadOnly())
	}
	if err := h.SetPermissionMode(permission.ModeSupervised); err != nil {
		t.Fatalf("SetPermissionMode(supervised): %v", err)
	}
	if eng.DefaultCommand() != runtime.PermissionAsk || eng.DefaultWrite() != runtime.PermissionAsk {
		t.Fatalf("supervised defaults = (%v, %v), want (ask, ask)", eng.DefaultCommand(), eng.DefaultWrite())
	}
	if err := h.SetPermissionMode(permission.ModePermissive); err != nil {
		t.Fatalf("SetPermissionMode(permissive): %v", err)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "sub"}, Cwd: cwd}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("permissive mode should allow rm -rf sub, got %+v", dec)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"sudo", "ls"}, Cwd: cwd}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("permissive mode should keep sudo denied, got %+v", dec)
	}
	if err := h.SetPermissionMode(permission.ModeStandard); err != nil {
		t.Fatalf("SetPermissionMode(standard): %v", err)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "sub"}, Cwd: cwd}); dec.Action != runtime.PermissionAsk {
		t.Fatalf("standard mode should restore destructive ask on rm -rf sub, got %+v", dec)
	}
	if err := h.SetPermissionMode("invalid"); err == nil {
		t.Fatal("expected invalid permission mode to fail")
	}
}

func TestOpenRulesModeOverridesPreset(t *testing.T) {
	cwd := t.TempDir()
	fc, _ := permission.Preset(permission.ModeStandard)
	fc.Mode = permission.ModeReadOnly
	fc.Command.Allow = append(fc.Command.Allow, "customtool")

	h, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: &scriptedProvider{}, Model: "mock/test"},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &fc},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	eng := h.PermissionEngine()
	if eng == nil {
		t.Fatal("expected live policy engine")
	}
	if !eng.IsReadOnly() || eng.DefaultCommand() != runtime.PermissionDeny || eng.DefaultWrite() != runtime.PermissionDeny {
		t.Fatalf("expected Rules.Mode=readonly compiled at Open, got cmd=%v write=%v ro=%v",
			eng.DefaultCommand(), eng.DefaultWrite(), eng.IsReadOnly())
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"customtool", "run"}, Cwd: cwd}); dec.Action != runtime.PermissionAllow {
		t.Fatalf("expected custom FileConfig allow rule preserved under Mode overlay, got %+v", dec)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "a.txt"}, Cwd: cwd}); dec.Action != runtime.PermissionDeny {
		t.Fatalf("expected mutating command denied under ModeReadOnly overlay, got %+v", dec)
	}
}

func TestLongLivedHarnessPerRunApproverAndToollessInvariant(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "del.txt"), []byte("del"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		switch call {
		case 0: // Turn 1 (unattended Pulse with DenyApprover): rm -rf keep.txt must be blocked
			in, _ := json.Marshal(map[string]string{"command": "rm -rf keep.txt"})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "bash", Input: in}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		case 1:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "blocked"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 2: // Turn 2 (async IM with SuspendApprover): rm -rf del.txt must suspend pre-flight, then execute on Resume
			in, _ := json.Marshal(map[string]string{"command": "rm -rf del.txt"})
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "im1", Name: "bash", Input: in}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		default:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "resumed-done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		}
	}}

	// Single long-lived Harness opened with an interactive Approver (would allow if called).
	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{
			Approver: runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) {
				return true, nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// 1. Unattended Pulse overrides Approver with runtime.DenyApprover() -> keep.txt survives!
	res1, err := h.Run(context.Background(), runtime.RunInput{
		SessionID: "pulse-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("cleanup")},
		Approver:  runtime.DenyApprover(),
	})
	if err != nil || res1.StopReason != runtime.StopEndTurn {
		t.Fatalf("pulse run failed: res=%+v err=%v", res1, err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "keep.txt")); err != nil {
		t.Fatalf("keep.txt should NOT have been removed under DenyApprover: %v", err)
	}

	// 2. Async IM turn on the SAME Harness overrides Approver with runtime.SuspendApprover() -> suspends & resumes cleanly!
	res2, err := h.Run(context.Background(), runtime.RunInput{
		SessionID: "im-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("remove del.txt")},
		Approver:  runtime.SuspendApprover(),
	})
	if err != nil || res2.StopReason != runtime.StopSuspended || res2.PendingAction == nil {
		t.Fatalf("expected IM turn to suspend on rm -rf, got res=%+v err=%v", res2, err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "del.txt")); err != nil {
		t.Fatalf("del.txt must still exist before Resume approval: %v", err)
	}
	var resumeEvents []runtime.Event
	approved := true
	res3, err := h.Agent.ResumeSuspended(context.Background(), runtime.ResumeInput{
		SessionID: "im-1",
		Token:     res2.PendingAction.Token,
		Approved:  &approved,
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			resumeEvents = append(resumeEvents, ev)
		}),
	})
	if err != nil || res3.StopReason != runtime.StopEndTurn || res3.Message.Text() != "resumed-done" {
		t.Fatalf("Resume failed: res=%+v err=%v", res3, err)
	}
	if len(resumeEvents) == 0 {
		t.Fatal("expected per-resume Sink to receive events")
	}
	if _, err := os.Stat(filepath.Join(cwd, "del.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected del.txt removed after Resume approval, stat err=%v", err)
	}

	// 3. Tool-less Harness (DisableWorkspace: true, no tools) must NOT emit Permission mode hint.
	var capturedSys string
	toollessProv := &scriptedProvider{next: func(_ int, req runtime.ModelRequest) []runtime.ModelEvent {
		capturedSys = req.System.StaticPrefix
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "hello"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	hBare, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: toollessProv, Model: "mock/test"},
		Workspace:  WorkspaceConfig{DisableWorkspace: true},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeStandard}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hBare.Close()
	if _, err := hBare.RunText(context.Background(), "bare", "hi"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(capturedSys, "Permission mode:") {
		t.Fatalf("tool-less Harness must not emit Permission mode hint, got:\n%s", capturedSys)
	}
}

func TestOpenSharedRouterInheritsDefaultModel(t *testing.T) {
	// Long-lived server pattern: caller builds one shared *llmprovider.Router and passes
	// only Config.Provider without repeating Config.Model or Config.Router.
	r := llmprovider.BuildRouter(llmprovider.RouterConfig{
		DefaultModel: "deepseek/deepseek-flash",
		DeepSeek:     llmprovider.EndpointConfig{APIKey: "sk-test"},
	})
	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: r},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	if h.Router != r {
		t.Fatal("expected h.Router to preserve shared *llmprovider.Router")
	}
	if h.Agent.ContextWindow() != 1_000_000 {
		t.Fatalf("expected context window inferred from router DefaultModel (deepseek-flash = 1M), got %d", h.Agent.ContextWindow())
	}
}

func TestOpenOptionsLifecycleAndRollback(t *testing.T) {
	var order []string
	prov := &scriptedProvider{next: func(int, runtime.ModelRequest) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	// 1. Rollback cleans up already-registered OnClose hooks if a later Extension fails.
	_, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
	},
		runtime.ExtensionFunc(func(_ context.Context, r runtime.ExtensionRegistrar) error {
			r.OnClose(func() error {
				order = append(order, "rollback-1")
				return nil
			})
			return nil
		}),
		runtime.ExtensionFunc(func(_ context.Context, _ runtime.ExtensionRegistrar) error {
			return io.ErrUnexpectedEOF
		}),
	)
	if err == nil {
		t.Fatal("expected Open to fail when second Extension returns error")
	}
	if len(order) != 1 || order[0] != "rollback-1" {
		t.Fatalf("expected rollback cleanup of first Extension, got %v", order)
	}

	// 2. Successful Open runs OnClose hooks in LIFO order on Close().
	order = nil
	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
	},
		runtime.ExtensionFunc(func(_ context.Context, r runtime.ExtensionRegistrar) error {
			r.OnClose(func() error { order = append(order, "first"); return nil })
			return nil
		}),
		runtime.ExtensionFunc(func(_ context.Context, r runtime.ExtensionRegistrar) error {
			r.OnClose(func() error { order = append(order, "second"); return nil })
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(order) != 2 || order[0] != "second" || order[1] != "first" {
		t.Fatalf("expected LIFO close order [second first], got %v", order)
	}
}

type concurrentMockProvider struct {
	mu   sync.Mutex
	fn   func(call int, req runtime.ModelRequest) []runtime.ModelEvent
	reqs []runtime.ModelRequest
	n    int
}

func (p *concurrentMockProvider) ID() string { return "mock" }
func (p *concurrentMockProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *concurrentMockProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.mu.Lock()
	call := p.n
	p.n++
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return &scriptedStream{events: p.fn(call, req)}, nil
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHarnessBashBackgroundJobsAcrossTurns(t *testing.T) {
	ws := t.TempDir()
	var turn int
	prov := &concurrentMockProvider{fn: func(_ int, _ runtime.ModelRequest) []runtime.ModelEvent {
		turn++
		switch turn {
		case 1:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "c1",
					Name:  "bash",
					Input: mustJSON(t, map[string]any{"command": `sh -c 'echo booted; sleep 30' > srv.log 2>&1 &`}),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		case 2:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "c2",
					Name:  "bash",
					Input: mustJSON(t, map[string]any{"command": `sleep 0.1; jobs && cat srv.log`}),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		default:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "server checked"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		}
	}}

	var jobCheckOutput string
	h, err := Open(context.Background(), Config{
		Model:      ModelConfig{LLMProvider: prov},
		Workspace:  WorkspaceConfig{Cwd: ws},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeStandard}},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil && ev.ToolResult.ToolCallID == "c2" {
				jobCheckOutput = ev.ToolResult.Content
			}
		})},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	res, err := h.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("start server and check jobs")},
	})
	if err != nil || res.StopReason != runtime.StopEndTurn {
		t.Fatalf("Run failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(jobCheckOutput, "Running") || !strings.Contains(jobCheckOutput, "booted") {
		t.Fatalf("expected running background job and log across bash tool calls, got:\n%s", jobCheckOutput)
	}

	// Harness.Close must stop the surviving background job cleanly.
	if err := h.Close(); err != nil {
		t.Fatalf("Harness.Close: %v", err)
	}
}

func TestOpenInjectsCleanEnvironmentBashDescriptionAndReadableArtifactSpill(t *testing.T) {
	ws := t.TempDir()
	refDir := t.TempDir()

	var capturedPrefix string
	var bashDesc string
	var spilledPath string
	var readArtifactResult string
	step := 0
	prov := &concurrentMockProvider{fn: func(_ int, req runtime.ModelRequest) []runtime.ModelEvent {
		step++
		if step == 1 {
			capturedPrefix = req.System.StaticPrefix
			for _, ts := range req.Tools {
				if ts.Name == "bash" {
					bashDesc = ts.Description
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "b1",
					Name:  "bash",
					Input: mustJSON(t, map[string]any{"command": `i=0; while [ $i -lt 60 ]; do echo "row-$i-payload-0123456789abcdef"; i=$((i+1)); done`}),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		if step == 2 {
			// Extract the spilled artifact path from the bash tool result and inspect it with read.
			for _, tr := range lastToolResults(req) {
				const prefix = "full output saved to "
				if idx := strings.Index(tr, prefix); idx >= 0 {
					rest := tr[idx+len(prefix):]
					if end := strings.IndexByte(rest, ']'); end > 0 {
						spilledPath = strings.TrimSpace(rest[:end])
					}
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "r1",
					Name:  "read",
					Input: mustJSON(t, map[string]any{"path": spilledPath, "offset": 30, "limit": 5}),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "inspected"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	h, err := Open(context.Background(), Config{
		Model: ModelConfig{LLMProvider: prov},
		Tools: ToolsConfig{MaxConcurrency: 10},
		Workspace: WorkspaceConfig{
			Cwd:          ws,
			ReadOnlyDirs: []string{refDir},
			Shell: &workspace.ShellOptions{
				OutputLimit: 256,
			},
		},
		Permission: PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeStandard}},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil && ev.ToolResult.ToolCallID == "r1" {
				readArtifactResult = ev.ToolResult.Content
			}
		})},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	res, err := h.RunText(context.Background(), "env-test", "inspect output")
	if err != nil || res.StopReason != runtime.StopEndTurn {
		t.Fatalf("RunText failed: res=%+v err=%v", res, err)
	}

	// <environment> stays minimal: host + cwd only; no read-only dirs, no permission mode, no context window, no shell dump.
	for _, want := range []string{
		"<environment>",
		"Host:",
		"Working directory: " + ws,
		"<tools>",
		"up to 10 consecutive read-only tool calls (including pure read-only bash commands)",
	} {
		if !strings.Contains(capturedPrefix, want) {
			t.Fatalf("StaticPrefix missing %q:\n%s", want, capturedPrefix)
		}
	}
	for _, unwanted := range []string{
		"Additional read-only directories:",
		"Permission mode:",
		"context window",
		"<workspace_discipline>",
		"Shell (bash):",
	} {
		if strings.Contains(capturedPrefix, unwanted) {
			t.Fatalf("StaticPrefix should not contain %q:\n%s", unwanted, capturedPrefix)
		}
	}

	// bash ToolSpec.Description stays minimal without leaking internal agsh implementation details.
	if bashDesc != "Execute a shell command in the workspace." {
		t.Fatalf("unexpected bash tool description: %q", bashDesc)
	}
	if spilledPath == "" {
		t.Fatalf("expected bash output to spill to an artifact path")
	}
	if !strings.Contains(readArtifactResult, "30: row-29-payload-0123456789abcdef") {
		t.Fatalf("expected read tool to read spilled artifact cleanly, got:\n%s", readArtifactResult)
	}
}

func TestOpenResourceGroupedConfigHooksAndShellBuiltins(t *testing.T) {
	dir := t.TempDir()
	var sawModelMW, sawToolMW, sawSinkA, sawSinkB atomic.Bool
	var shellAuditCount atomic.Int32
	var capturedSys, capturedTail string

	prov := &scriptedProvider{next: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			capturedSys = req.System.StaticPrefix
			for _, m := range req.Messages {
				if m.Role == runtime.RoleUser {
					capturedTail += "\n" + m.Text()
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "d1", Name: "dyn_ping", Input: json.RawMessage(`{}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "b1", Name: "bash", Input: json.RawMessage(`{"command":"kv alpha | tr a-z A-Z"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: strings.Join(lastToolResults(req), "|")},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	builtins := agsh.NewBuiltinRegistry()
	builtins.Register("kv", func(_ context.Context, bio agsh.BuiltinIO, args []string) (uint8, error) {
		fmt.Fprintf(bio.Stdout, "found-%s\n", strings.Join(args, "-"))
		return 0, nil
	})

	h, err := Open(context.Background(), Config{
		Model: ModelConfig{
			LLMProvider: prov,
			Model:       "mock/test",
			Interceptors: []runtime.ModelInterceptor{
				func(next runtime.StreamFunc) runtime.StreamFunc {
					return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
						sawModelMW.Store(true)
						return next(ctx, req)
					}
				},
			},
		},
		Prompt: PromptConfig{
			Instructions: "Always verify facts.",
			RunReminders: []runtime.Reminder{runtime.ReminderFunc(func(_ context.Context, _ runtime.ReminderState) (string, error) {
				return "RUN-MEM-42", nil
			})},
			StepReminders: []runtime.Reminder{runtime.ReminderFunc(func(_ context.Context, _ runtime.ReminderState) (string, error) {
				return "STEP-PROBE-OK", nil
			})},
		},
		Tools: ToolsConfig{
			Sources: []runtime.ToolSource{runtime.ToolSourceFunc(func(_ context.Context, _ runtime.ToolSourceState) ([]runtime.Tool, error) {
				return []runtime.Tool{tool.NewFunc("dyn_ping", "dynamic ping", func(_ context.Context, _ struct{}) (string, error) {
					return "pong-dyn", nil
				}, tool.WithReadOnly())}, nil
			})},
			Interceptors: []runtime.ToolInterceptor{
				func(next runtime.ToolExecFunc) runtime.ToolExecFunc {
					return func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
						sawToolMW.Store(true)
						return next(ctx, call)
					}
				},
			},
		},
		Workspace: WorkspaceConfig{
			Cwd: dir,
			Shell: &workspace.ShellOptions{
				Builtins: builtins,
				Audit:    agsh.AuditFunc(func(agsh.AuditEvent) { shellAuditCount.Add(1) }),
			},
		},
		Permission: PermissionConfig{
			Rules: &permission.Rules{
				Mode:    permission.ModeSupervised,
				Command: permission.CommandRules{Allow: []string{"kv"}},
			},
		},
		Sinks: []runtime.EventSink{
			runtime.EventSinkFunc(func(ev runtime.Event) {
				if ev.Type == runtime.EventRunEnd {
					sawSinkA.Store(true)
				}
			}),
			runtime.EventSinkFunc(func(ev runtime.Event) {
				if ev.Type == runtime.EventRunEnd {
					sawSinkB.Store(true)
				}
			}),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	res, err := h.RunText(context.Background(), "s-sdk", "run all")
	if err != nil {
		t.Fatalf("RunText: %v", err)
	}
	if !strings.Contains(res.Message.Text(), "pong-dyn") || !strings.Contains(res.Message.Text(), "FOUND-ALPHA") {
		t.Fatalf("expected dynamic tool and agsh builtin output, got %q", res.Message.Text())
	}
	if !strings.Contains(capturedSys, "Always verify facts.") {
		t.Fatalf("expected Prompt.Instructions in StaticPrefix, got:\n%s", capturedSys)
	}
	if !strings.Contains(capturedTail, "RUN-MEM-42") || !strings.Contains(capturedTail, "STEP-PROBE-OK") {
		t.Fatalf("expected run/step reminders, got:\n%s", capturedTail)
	}
	if !sawModelMW.Load() || !sawToolMW.Load() || !sawSinkA.Load() || !sawSinkB.Load() || shellAuditCount.Load() == 0 {
		t.Fatalf("missing hook execution: model=%v tool=%v sinkA=%v sinkB=%v shellAudit=%d",
			sawModelMW.Load(), sawToolMW.Load(), sawSinkA.Load(), sawSinkB.Load(), shellAuditCount.Load())
	}
}

func TestOpenPermissionCheckersPreserveAgshAndModeSwitch(t *testing.T) {
	dir := t.TempDir()
	var deleteCalls, approverSeen atomic.Int32

	prov := &scriptedProvider{next: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
		switch call {
		case 0:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "del1", Name: "delete_order", Input: json.RawMessage(`{"id":"ord-1"}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "bash1", Name: "bash", Input: json.RawMessage(`{"command":"git push origin main"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		case 1:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: strings.Join(lastToolResults(req), " || ")},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 2:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "w1", Name: "write", Input: json.RawMessage(`{"path":"x.txt","content":"no"}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "del2", Name: "delete_order", Input: json.RawMessage(`{"id":"ord-2"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		default:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: strings.Join(lastToolResults(req), " || ")},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		}
	}}

	h, err := Open(context.Background(), Config{
		Model: ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Tools: ToolsConfig{
			Static: []runtime.Tool{tool.NewFunc("delete_order", "Delete order", func(_ context.Context, in struct {
				ID string `json:"id"`
			}) (string, error) {
				deleteCalls.Add(1)
				return "deleted " + in.ID, nil
			})},
		},
		Workspace: WorkspaceConfig{Cwd: dir},
		Permission: PermissionConfig{
			Rules: &permission.Rules{Mode: permission.ModeStandard},
			Checkers: []runtime.PermissionChecker{
				runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
					if call.Name == "delete_order" {
						return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "confirm order deletion"}, nil
					}
					return runtime.PermissionDecision{Action: runtime.PermissionPass}, nil
				}),
			},
			Approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
				if call.Name == "delete_order" {
					approverSeen.Add(1)
					return true, nil
				}
				return false, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	r1, err := h.RunText(context.Background(), "s-perm", "turn 1")
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if deleteCalls.Load() != 1 || approverSeen.Load() != 1 {
		t.Fatalf("expected delete_order approved, calls=%d seen=%d", deleteCalls.Load(), approverSeen.Load())
	}
	if !strings.Contains(r1.Message.Text(), "denied") && !strings.Contains(r1.Message.Text(), "approval") {
		t.Fatalf("expected bash git push to remain gated by standard agsh guardrails, got: %s", r1.Message.Text())
	}

	if err := h.SetPermissionMode(permission.ModeReadOnly); err != nil {
		t.Fatalf("SetPermissionMode: %v", err)
	}
	if _, err := h.RunText(context.Background(), "s-perm", "turn 2"); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected write blocked after SetPermissionMode(readonly), stat err=%v", err)
	}
	if deleteCalls.Load() != 2 || approverSeen.Load() != 2 {
		t.Fatalf("expected layered policy preserved across SetPermissionMode, calls=%d seen=%d", deleteCalls.Load(), approverSeen.Load())
	}
}

func TestRefactorSecurityInvariantsAndShellOverrides(t *testing.T) {
	ctx := context.Background()

	// 1. SubAgentTool with outbound network must NOT advertise ReadOnly=true.
	subNet, err := NewSubAgentTool(SubAgentConfig{
		Name:        "net_agent",
		LLMProvider: &scriptedProvider{},
		Model:       "mock/test",
		Rules: &permission.Rules{
			Sandbox: permission.SandboxRules{Network: "all"},
		},
	})
	if err != nil {
		t.Fatalf("NewSubAgentTool: %v", err)
	}
	if subNet.Spec().ReadOnly {
		t.Fatal("sub-agent with Sandbox.Network=all must not advertise ReadOnly=true")
	}

	// 2. Sub-agent zero-approval policy denies destructive tools.
	var destructiveRan atomic.Int32
	subGuard, err := NewSubAgentTool(SubAgentConfig{
		Name:             "guarded_sub",
		DisableWorkspace: true,
		LLMProvider: &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
						ID: "d1", Name: "nuke", Input: json.RawMessage(`{}`),
					}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		}},
		Model: "mock/test",
		Tools: []runtime.Tool{
			tool.NewFunc("nuke", "Destructive tool", func(_ context.Context, _ struct{}) (string, error) {
				destructiveRan.Add(1)
				return "boom", nil
			}, tool.WithDestructive()),
		},
	})
	if err != nil {
		t.Fatalf("NewSubAgentTool guarded: %v", err)
	}
	resSub, err := subGuard.Execute(ctx, runtime.ToolCall{ID: "call-1", Name: "guarded_sub", Input: json.RawMessage(`{"task":"test"}`)})
	if err != nil || resSub.IsError {
		t.Fatalf("subagent execute: res=%+v err=%v", resSub, err)
	}
	if destructiveRan.Load() != 0 {
		t.Fatalf("sub-agent destructive tool guard failed: ran=%d", destructiveRan.Load())
	}

	// 3. Permission.Rules sandbox/read settings are compiled into the live permission engine and PathGuard.
	cwd := t.TempDir()
	restrictedFC, _ := permission.Preset(permission.ModeStandard)
	restrictedFC.Path.DefaultRead = "deny"
	restrictedFC.Sandbox.Network = "none"
	h, err := Open(ctx, Config{
		Model:      ModelConfig{LLMProvider: &scriptedProvider{}, Model: "mock/test"},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &restrictedFC},
	})
	if err != nil {
		t.Fatalf("Open with Permission.Rules overrides: %v", err)
	}
	defer h.Close()

	eng := h.PermissionEngine()
	if eng == nil || eng.PathGuard() == nil || eng.PathGuard().DefaultRead() != agsh.ReadDeny {
		t.Fatal("expected Permission.Rules.Path.DefaultRead=deny compiled into PathGuard")
	}
	// Switching from readonly -> standard must preserve user's explicit sandbox.network="none".
	if err := h.SetPermissionMode(permission.ModeReadOnly); err != nil {
		t.Fatalf("SetPermissionMode(readonly): %v", err)
	}
	if err := h.SetPermissionMode(permission.ModeStandard); err != nil {
		t.Fatalf("SetPermissionMode(standard): %v", err)
	}
	if got := h.ShellEnvironmentInfo().Network; got != "none" {
		t.Fatalf("expected explicit sandbox.network=none preserved across SetPermissionMode, got %q", got)
	}

	// 4. SuspendApprover preserves custom Permission.Rules on bash pre-flight.
	customFC, _ := permission.Preset(permission.ModeStandard)
	customFC.Command.Deny = append(customFC.Command.Deny, "customblocked")
	provSusp := &scriptedProvider{next: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "b1", Name: "bash", Input: json.RawMessage(`{"command":"customblocked arg"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: strings.Join(lastToolResults(req), " | ")},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	hSusp, err := Open(ctx, Config{
		Model:      ModelConfig{LLMProvider: provSusp, Model: "mock/test"},
		Workspace:  WorkspaceConfig{Cwd: cwd},
		Permission: PermissionConfig{Rules: &customFC, Approver: runtime.SuspendApprover()},
	})
	if err != nil {
		t.Fatalf("Open SuspendApprover + custom FileConfig: %v", err)
	}
	defer hSusp.Close()

	rSusp, err := hSusp.RunText(ctx, "s-custom-fc", "try customblocked")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if rSusp.StopReason != runtime.StopEndTurn || !strings.Contains(strings.ToLower(rSusp.Message.Text()), "deny:customblocked") {
		t.Fatalf("expected custom FileConfig deny rule enforced under SuspendApprover, got stop=%s text=%q", rSusp.StopReason, rSusp.Message.Text())
	}
}

func TestOpenExclusiveStopConditionsCanOmitRepeatFailLimit(t *testing.T) {
	failTool := tool.NewFunc("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", fmt.Errorf("connection refused")
	}, tool.WithReadOnly())

	makeCall := func(id string) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: id, Name: "broken", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}
	}
	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call < 4 {
			return makeCall(fmt.Sprintf("c%d", call+1))
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "gave up"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
		Tools:     ToolsConfig{Static: []runtime.Tool{failTool}},
		Policies:  PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(8))},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := h.Run(context.Background(), runtime.RunInput{
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("retry")},
		NoPersist:    true,
		SessionStore: store.NewEphemeralStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != runtime.StopEndTurn || res.Message.Text() != "gave up" {
		t.Fatalf("exclusive StopConditions without RepeatFailLimit must not stop the run, got stop=%s text=%q steps=%d", res.StopReason, res.Message.Text(), res.Steps)
	}
}

func TestOpenCustomDispatcherInjection(t *testing.T) {
	var truncatorCalled atomic.Bool
	echoTool := tool.NewFunc("echo", "Echo text", func(_ context.Context, _ struct{}) (string, error) {
		return "raw-output", nil
	}, tool.WithReadOnly())

	prov := &scriptedProvider{next: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "e1", Name: "echo", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: strings.Join(lastToolResults(req), "|")},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}
	}}

	h, err := Open(context.Background(), Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
		Tools: ToolsConfig{
			Static: []runtime.Tool{echoTool},
			Dispatcher: dispatch.New(dispatch.WithTruncator(dispatch.OutputTruncatorFunc(func(name, out string) string {
				truncatorCalled.Store(true)
				return "truncated:" + name + ":" + out
			}))),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	res, err := h.RunText(context.Background(), "disp-1", "run echo")
	if err != nil {
		t.Fatalf("RunText: %v", err)
	}
	if !truncatorCalled.Load() {
		t.Fatal("expected custom Tools.Dispatcher truncator to be invoked")
	}
	if !strings.Contains(res.Message.Text(), "truncated:echo:raw-output") {
		t.Fatalf("expected truncated tool output, got %q", res.Message.Text())
	}
}

func TestHarnessEmbeddedAgentLifecycleAndSessionSubsystem(t *testing.T) {
	ctx := context.Background()
	toolEntered := make(chan struct{}, 1)
	toolRelease := make(chan struct{})
	var callNum atomic.Int32

	prov := &scriptedProvider{next: func(_ int, _ runtime.ModelRequest) []runtime.ModelEvent {
		switch callNum.Add(1) {
		case 1:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "reply-1"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 2:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "fork-reply"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 3:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "blk1", Name: "wait_tool", Input: json.RawMessage(`{}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		case 4:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "steered-done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 5:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "followup-done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		default:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "susp1", Name: "gated_tool", Input: json.RawMessage(`{}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
	}}

	h, err := Open(ctx, Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
		Tools: ToolsConfig{
			Static: []runtime.Tool{
				tool.NewFunc("wait_tool", "Blocks until released", func(_ context.Context, _ struct{}) (string, error) {
					select {
					case toolEntered <- struct{}{}:
					default:
					}
					<-toolRelease
					return "released", nil
				}),
				tool.NewFunc("gated_tool", "Requires approval", func(_ context.Context, _ struct{}) (string, error) {
					return "gated-ok", nil
				}),
			},
		},
		Permission: PermissionConfig{
			Rules: &permission.Rules{Mode: permission.ModeStandard},
			Checkers: []runtime.PermissionChecker{
				runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
					if call.Name == "gated_tool" {
						return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "need approval"}, nil
					}
					return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
				}),
			},
		},
		Session: SessionConfig{
			Engine: compact.NewEngine(compact.WithCompactor(compact.CompactorFunc(func(_ context.Context, _ compact.State) (compact.Output, error) {
				return compact.Output{Summary: "## Compacted\nSummary text"}, nil
			}))),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// 1. Run via promoted *runtime.Agent methods, inspect/compact/fork via session subsystem.
	r1, err := h.RunText(ctx, "chat-1", "hello")
	if err != nil || r1.SessionID != "chat-1" || r1.Message.Text() != "reply-1" {
		t.Fatalf("RunText: res=%+v err=%v", r1, err)
	}
	exists, err := session.Exists(ctx, h.Store, "chat-1")
	if err != nil || !exists {
		t.Fatalf("session.Exists: (%v, %v)", exists, err)
	}
	recs, err := session.History(ctx, h.Store, "chat-1")
	if err != nil || len(recs) < 2 {
		t.Fatalf("session.History: %d recs err=%v", len(recs), err)
	}
	summary, err := session.Compact(ctx, session.CompactOptions{Agent: h.Agent, SessionID: "chat-1"})
	if err != nil || !strings.Contains(summary, "Summary text") {
		t.Fatalf("session.Compact: summary=%q err=%v", summary, err)
	}
	forkID, err := session.Fork(ctx, session.ForkOptions{Agent: h.Agent, SourceSessionID: "chat-1", NewSessionID: "chat-1-fork"})
	if err != nil || forkID != "chat-1-fork" {
		t.Fatalf("session.Fork: id=%q err=%v", forkID, err)
	}
	rFork, err := h.RunText(ctx, forkID, "continue on fork")
	if err != nil || rFork.Message.Text() != "fork-reply" {
		t.Fatalf("fork RunText: res=%+v err=%v", rFork, err)
	}

	// 2. Live IsRunning / Steer / FollowUp promoted directly on *Harness.
	runDone := make(chan struct {
		res *runtime.RunResult
		err error
	}, 1)
	go func() {
		res, rerr := h.RunText(ctx, "live-1", "start blocking")
		runDone <- struct {
			res *runtime.RunResult
			err error
		}{res, rerr}
	}()
	<-toolEntered
	if !h.IsRunning("live-1") {
		t.Fatal("expected h.IsRunning() == true")
	}
	if !h.Steer("live-1", runtime.TextBlock("adjust course")) {
		t.Fatal("expected h.Steer() == true")
	}
	if !h.FollowUp("live-1", runtime.TextBlock("follow up now")) {
		t.Fatal("expected h.FollowUp() == true")
	}
	close(toolRelease)
	gotLive := <-runDone
	if gotLive.err != nil || gotLive.res.Message.Text() != "followup-done" {
		t.Fatalf("live run failed: res=%+v err=%v", gotLive.res, gotLive.err)
	}

	// 3. Pending / CancelPending promoted directly on *Harness.
	resSusp, err := h.Run(ctx, runtime.RunInput{
		SessionID: "susp-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("run gated")},
		Approver:  runtime.SuspendApprover(),
	})
	if err != nil || resSusp.StopReason != runtime.StopSuspended || resSusp.PendingAction == nil {
		t.Fatalf("expected suspend, got res=%+v err=%v", resSusp, err)
	}
	pending, err := h.Pending(ctx, "susp-1")
	if err != nil || pending == nil || pending.Token != resSusp.PendingAction.Token {
		t.Fatalf("Pending: %+v err=%v", pending, err)
	}
	if err := h.CancelPending(ctx, "susp-1", "user aborted"); err != nil {
		t.Fatalf("CancelPending: %v", err)
	}
	afterCancel, err := h.Pending(ctx, "susp-1")
	if err != nil || afterCancel != nil {
		t.Fatalf("expected no pending action after CancelPending, got %+v err=%v", afterCancel, err)
	}
}

type spyAsyncEngine struct {
	runtime.SessionEngine
	asyncEnabled bool
	setCalls     int
}

func (e *spyAsyncEngine) ScheduleAsync(context.Context, runtime.SessionCompactRequest) {}
func (e *spyAsyncEngine) CancelAsync(string)                                           {}
func (e *spyAsyncEngine) SetAsync(enabled bool) {
	e.setCalls++
	e.asyncEnabled = enabled
}

func TestSessionConfigAsyncCompaction(t *testing.T) {
	ctx := context.Background()

	t.Run("declarative true enables async compaction on Engine", func(t *testing.T) {
		spy := &spyAsyncEngine{SessionEngine: compact.NewEngine()}
		h, err := Open(ctx, Config{
			Model:     ModelConfig{LLMProvider: &stubProvider{}, Model: "stub/m"},
			Workspace: WorkspaceConfig{DisableWorkspace: true},
			Session:   SessionConfig{Engine: spy, AsyncCompaction: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if !spy.asyncEnabled || spy.setCalls != 1 {
			t.Fatalf("expected AsyncCompaction=true to call SetAsync(true) once, got enabled=%v calls=%d", spy.asyncEnabled, spy.setCalls)
		}
	})

	t.Run("zero-value false preserves preconfigured async Engine", func(t *testing.T) {
		spy := &spyAsyncEngine{SessionEngine: compact.NewEngine(), asyncEnabled: true}
		h, err := Open(ctx, Config{
			Model:     ModelConfig{LLMProvider: &stubProvider{}, Model: "stub/m"},
			Workspace: WorkspaceConfig{DisableWorkspace: true},
			Session:   SessionConfig{Engine: spy},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if !spy.asyncEnabled || spy.setCalls != 0 {
			t.Fatalf("expected zero-value AsyncCompaction=false not to clobber custom Engine, got enabled=%v calls=%d", spy.asyncEnabled, spy.setCalls)
		}
	})
}
