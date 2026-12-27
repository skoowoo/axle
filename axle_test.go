package axle

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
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

func TestRootFacadeSingleImportWorkflow(t *testing.T) {
	type lookupIn struct {
		Key string `json:"key"`
	}
	type Report struct {
		Status string `json:"status"`
		Value  string `json:"value"`
	}

	lookupTool := NewFuncTool(
		"lookup",
		"Look up a key",
		func(ctx context.Context, in lookupIn) (string, error) {
			info, ok := RunInfoFromContext(ctx)
			if !ok || info.SessionID == "" {
				t.Errorf("expected RunInfo in tool context")
			}
			return "val:" + in.Key, nil
		},
		FuncToolReadOnly(),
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
		Provider:         prov,
		Model:            "stub/test",
		DisableWorkspace: true,
		Tools:            []Tool{lookupTool},
		PermissionMode:   ModeSupervised,
		Sink: EventSinkFunc(func(ev Event) {
			if ev.Type == EventRunEnd && ev.StopReason == StopEndTurn {
				sawEnd = true
			}
		}),
		AgentOptions: []AgentOption{
			WithMaxSteps(8),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	out, err := RunTyped[Report](context.Background(), h, RunInput{
		SessionID: "facade-1",
		Blocks:    []ContentBlock{TextBlock("lookup alpha")},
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

type staticSkills []runtime.SkillMeta

func (s staticSkills) List(context.Context) ([]runtime.SkillMeta, error) { return s, nil }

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
		Provider:       prov,
		Model:          "mock/test",
		Cwd:            cwd,
		Skills:         []runtime.SkillSource{staticSkills{{Name: "host-skill", Description: "from host", Path: skillPath}}},
		PermissionMode: permission.ModePermissive,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
		NoPersist: true,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prov.last.System.StaticPrefix, skillPath) {
		t.Fatalf("prompt missing host skill path %q:\n%s", skillPath, prov.last.System.StaticPrefix)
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
		Provider:       prov,
		Model:          "mock/test",
		Cwd:            t.TempDir(),
		PermissionMode: permission.ModePermissive,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
		NoPersist: true,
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
		Provider:       prov,
		Model:          "mock/test",
		Cwd:            cwd,
		Skills:         []runtime.SkillSource{staticSkills{{Name: "outside", Description: "outside cwd", Path: skillPath}}},
		PermissionMode: permission.ModePermissive,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("read skill")},
		NoPersist: true,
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

func TestOpenWrapFSCanDenyPaths(t *testing.T) {
	cwd := t.TempDir()
	secret := filepath.Join(cwd, "secret.txt")
	if err := os.WriteFile(secret, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
		if call == 0 {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "r1", Name: "read", Input: json.RawMessage(`{"path":"secret.txt"}`),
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
		Provider:       prov,
		Model:          "mock/test",
		Cwd:            cwd,
		PermissionMode: permission.ModePermissive,
		Workspace: &WorkspaceConfig{
			WrapFS: func(fs workspace.FS) workspace.FS {
				return denyFS{inner: fs, deny: secret}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("read secret")},
		NoPersist: true,
	}); err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, msg := range lastToolResults(prov.last) {
		if strings.Contains(msg, "denied") {
			blocked = true
		}
		if strings.Contains(msg, "nope") {
			t.Fatal("WrapFS allowed denied file contents")
		}
	}
	if !blocked {
		t.Fatalf("expected WrapFS deny error, got %v", lastToolResults(prov.last))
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
		Provider:       prov,
		Model:          "mock/test",
		Cwd:            cwd,
		Skills:         []runtime.SkillSource{staticSkills{{Name: "ext", Description: "ext", Path: skillPath}}},
		PermissionMode: permission.ModePermissive,
		Workspace: &WorkspaceConfig{
			DisableProjectContext: true,
		},
		AgentOptions: []runtime.Option{runtime.WithMaxSteps(5)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("try overwrite skill")},
		NoPersist: true,
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prov.last.System.StaticPrefix, "secret repo rule") {
		t.Fatalf("DisableProjectContext did not suppress AGENTS.md:\n%s", prov.last.System.StaticPrefix)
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
		Provider:         prov,
		Model:            "mock/test",
		DisableWorkspace: true,
		Instructions:     "Pure business agent.",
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
		Provider:         prov,
		Model:            "mock/test",
		Cwd:              customCwd,
		DisableWorkspace: true,
		Instructions:     "Custom workspace agent.",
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

type denyFS struct {
	inner workspace.FS
	deny  string
}

func (d denyFS) Resolve(path string) (string, error) {
	abs, err := d.inner.Resolve(path)
	if err != nil {
		return "", err
	}
	deny := d.deny
	if resolved, err := filepath.EvalSymlinks(deny); err == nil {
		deny = resolved
	}
	if abs == deny {
		return "", errDenied
	}
	return abs, nil
}

func (d denyFS) Open(path string) (io.ReadCloser, error) {
	if _, err := d.Resolve(path); err != nil {
		return nil, err
	}
	return d.inner.Open(path)
}

func (d denyFS) Stat(path string) (os.FileInfo, error) {
	if _, err := d.Resolve(path); err != nil {
		return nil, err
	}
	return d.inner.Stat(path)
}

func (d denyFS) ReadFile(path string) ([]byte, error) {
	if _, err := d.Resolve(path); err != nil {
		return nil, err
	}
	return d.inner.ReadFile(path)
}

func (d denyFS) WriteFile(path string, data []byte, perm os.FileMode) error {
	if _, err := d.Resolve(path); err != nil {
		return err
	}
	return d.inner.WriteFile(path, data, perm)
}

func (d denyFS) Walk(root string, fn func(path string, isDir bool) error) error {
	return d.inner.Walk(root, fn)
}

var errDenied = errString("denied")

type errString string

func (e errString) Error() string { return string(e) }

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
		Provider:       prov,
		Model:          "mock/test",
		Cwd:            cwd,
		PermissionMode: permission.ModeReadOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("check shell")},
		NoPersist: true,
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
		Provider:       prov,
		Model:          "mock/test",
		Cwd:            cwd,
		PermissionMode: permission.ModeSupervised,
		Approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
			approvedCmds = append(approvedCmds, permission.ExtractBashCommand(call.Input))
			return true, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("create file")},
		NoPersist: true,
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
		Provider: prov,
		Model:    "mock/test",
		Cwd:      cwd,
		Approver: runtime.ApproverFunc(func(_ context.Context, _ runtime.ToolCall, _ string) (bool, error) {
			prompts++
			return true, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if _, err := h.Run(context.Background(), runtime.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("create and remove")},
		NoPersist: true,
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
		Provider: prov,
		Model:    "mock/test",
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

func TestSetPermissionModeSyncsAgshEngine(t *testing.T) {
	cwd := t.TempDir()
	fc := workspace.DefaultAgshFileConfig()
	h, err := Open(context.Background(), Config{
		Provider: &scriptedProvider{},
		Model:    "mock/test",
		Cwd:      cwd,
		Workspace: &WorkspaceConfig{
			Shell: &workspace.AgshConfig{FileConfig: &fc},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	eng := h.AgshEngine()
	if eng == nil {
		t.Fatal("expected live agsh engine")
	}
	if err := h.SetPermissionMode(permission.ModeReadOnly); err != nil {
		t.Fatalf("SetPermissionMode(readonly): %v", err)
	}
	if got := eng.Mode().String(); got != "readonly" {
		t.Fatalf("agsh mode = %q, want readonly", got)
	}
	if err := h.SetPermissionMode(permission.ModeSupervised); err != nil {
		t.Fatalf("SetPermissionMode(supervised): %v", err)
	}
	if got := eng.Mode().String(); got != "ask" {
		t.Fatalf("agsh mode = %q, want ask", got)
	}
	if err := h.SetPermissionMode(permission.ModePermissive); err != nil {
		t.Fatalf("SetPermissionMode(permissive): %v", err)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "sub"}, Cwd: cwd}); dec.Action != agsh.Allow {
		t.Fatalf("permissive mode should allow rm -rf sub, got %+v", dec)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"sudo", "ls"}, Cwd: cwd}); dec.Action != agsh.Deny {
		t.Fatalf("permissive mode should keep sudo denied, got %+v", dec)
	}
	if err := h.SetPermissionMode(permission.ModeStandard); err != nil {
		t.Fatalf("SetPermissionMode(standard): %v", err)
	}
	if dec := eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "sub"}, Cwd: cwd}); dec.Action != agsh.Ask {
		t.Fatalf("standard mode should restore destructive ask on rm -rf sub, got %+v", dec)
	}
	if err := h.SetPermissionMode("invalid"); err == nil {
		t.Fatal("expected invalid permission mode to fail")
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
		Provider: prov,
		Model:    "mock/test",
		Cwd:      cwd,
		Approver: runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) {
			return true, nil
		}),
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
	res3, err := h.Agent.Resume(context.Background(), runtime.ResumeInput{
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
		Provider:         toollessProv,
		Model:            "mock/test",
		DisableWorkspace: true,
		PermissionMode:   permission.ModeStandard,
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
	// Long-lived server pattern: caller builds one shared *provider.Router and passes
	// only Config.Provider without repeating Config.Model or Config.Router.
	r := provider.BuildRouter(provider.RouterConfig{
		DefaultModel: "deepseek/deepseek-flash",
		DeepSeek:     provider.EndpointConfig{APIKey: "sk-test"},
	})
	h, err := Open(context.Background(), Config{
		Provider:         r,
		DisableWorkspace: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	if h.Router != r {
		t.Fatal("expected h.Router to preserve shared *provider.Router")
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

	// 1. Rollback cleans up already-registered OnClose hooks if a later Option fails.
	_, err := Open(context.Background(), Config{
		Provider:         prov,
		Model:            "mock/test",
		DisableWorkspace: true,
	},
		func(_ context.Context, oc *OpenContext) error {
			oc.OnClose(func() error {
				order = append(order, "rollback-1")
				return nil
			})
			return nil
		},
		func(_ context.Context, _ *OpenContext) error {
			return io.ErrUnexpectedEOF
		},
	)
	if err == nil {
		t.Fatal("expected Open to fail when second Option returns error")
	}
	if len(order) != 1 || order[0] != "rollback-1" {
		t.Fatalf("expected rollback cleanup of first Option, got %v", order)
	}

	// 2. Successful Open runs OnClose hooks in LIFO order on Close().
	order = nil
	h, err := Open(context.Background(), Config{
		Provider:         prov,
		Model:            "mock/test",
		DisableWorkspace: true,
	},
		func(_ context.Context, oc *OpenContext) error {
			oc.OnClose(func() error { order = append(order, "first"); return nil })
			return nil
		},
		func(_ context.Context, oc *OpenContext) error {
			oc.OnClose(func() error { order = append(order, "second"); return nil })
			return nil
		},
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

	// 3. Unmounted host file (must NOT be readable by subagent).
	secretHostFile := filepath.Join(hostRoot, "unmounted.txt")
	if err := os.WriteFile(secretHostFile, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}

	var capturedTmpDir string
	subProv := &concurrentMockProvider{
		fn: func(call int, req runtime.ModelRequest) []runtime.ModelEvent {
			switch call {
			case 0:
				// Extract the ephemeral workspace path from <subagent-workspace>.
				for _, line := range strings.Split(req.System.StaticPrefix, "\n") {
					if idx := strings.Index(line, "Temporary scratch workspace"); idx >= 0 {
						if colon := strings.LastIndex(line, ": "); colon >= 0 {
							capturedTmpDir = strings.TrimSpace(line[colon+2:])
						}
					}
				}
				return []runtime.ModelEvent{
					// Read attached read-only directory file and single file.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r1", Name: "read", Input: mustJSON(t, map[string]any{"path": roDirFile})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r2", Name: "read", Input: mustJSON(t, map[string]any{"path": roSingleFile})}},
					// Read copied directory file, copied single file, and seeded in-memory file.
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r3", Name: "read", Input: mustJSON(t, map[string]any{"path": "fixtures/data.txt"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r4", Name: "read", Input: mustJSON(t, map[string]any{"path": "input.json"})}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r5", Name: "read", Input: mustJSON(t, map[string]any{"path": "notes/checklist.md"})}},
					// Attempt to read .git inside copied dir (must not exist) and unmounted host file (must be denied).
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

	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:          "analyzer",
		Description:   "Analyze attached docs and fixtures",
		Provider:      subProv,
		Model:         "mock/sub",
		ReadOnlyPaths: []string{roDir},
		CopyPaths:     []string{copyDir},
		Files: map[string][]byte{
			"notes/checklist.md": []byte("SEEDED_CHECKLIST"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.AddReadOnlyPaths(roSingleFile); err != nil {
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
		Provider:         parentProv,
		Model:            "mock/parent",
		DisableWorkspace: true,
		Tools:            []runtime.Tool{sub},
		PermissionMode:   permission.ModeSupervised, // parent must auto-allow isolated read-only subagent without prompting
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventSubAgent {
				mu.Lock()
				subEvents++
				mu.Unlock()
			}
		}),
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
					// Shell input redirection reading unmounted host file -> denied by agsh PathGuard RestrictReads.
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

	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:     "shell_worker",
		Provider: subProv,
		Model:    "mock/sub",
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

	subProv := &concurrentMockProvider{
		fn: func(_ int, req runtime.ModelRequest) []runtime.ModelEvent {
			for _, line := range strings.Split(req.System.StaticPrefix, "\n") {
				if strings.Contains(line, "Temporary scratch workspace") {
					if colon := strings.LastIndex(line, ": "); colon >= 0 {
						d := strings.TrimSpace(line[colon+2:])
						mu.Lock()
						dirs[d] = struct{}{}
						mu.Unlock()
					}
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "ok"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 50, OutputTokens: 10}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}

	sub, err := NewSubAgentTool(SubAgentConfig{
		Name:     "worker",
		Provider: subProv,
		Model:    "mock/sub",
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
		Provider:         parentProv,
		Model:            "mock/parent",
		DisableWorkspace: true,
		Tools:            []runtime.Tool{sub},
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
	for d := range dirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("temp workspace %q was not cleaned up", d)
		}
	}
}

func TestSubAgentValidationAndDenyOnAsk(t *testing.T) {
	prov := &concurrentMockProvider{fn: func(int, runtime.ModelRequest) []runtime.ModelEvent { return nil }}

	if _, err := NewSubAgentTool(SubAgentConfig{
		Provider: prov,
		Files:    map[string][]byte{"../escape.txt": []byte("nope")},
	}); err == nil {
		t.Fatalf("expected path traversal error for ../escape.txt")
	}
	if _, err := NewSubAgentTool(SubAgentConfig{
		Provider: prov,
		Files:    map[string][]byte{"/abs/file.txt": []byte("nope")},
	}); err == nil {
		t.Fatalf("expected absolute path error for /abs/file.txt")
	}
	if _, err := NewSubAgentTool(SubAgentConfig{
		Provider: prov,
		Network:  "bogus",
	}); err == nil {
		t.Fatalf("expected error for invalid network mode")
	}
	if _, err := NewSubAgentTool(SubAgentConfig{
		Provider:  prov,
		Reasoning: "xhigh",
	}); err == nil {
		t.Fatalf("expected error for invalid subagent reasoning effort")
	}
	if _, err := Open(context.Background(), Config{
		Provider:         prov,
		DisableWorkspace: true,
		Reasoning:        "off",
	}); err == nil {
		t.Fatalf("expected error for invalid Open reasoning effort")
	}

	var gotDefaultReasoning ReasoningEffort
	h, err := Open(context.Background(), Config{
		Provider: &concurrentMockProvider{fn: func(_ int, req runtime.ModelRequest) []runtime.ModelEvent {
			gotDefaultReasoning = req.Reasoning
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "ok"},
				{Type: runtime.ModelEventDone, StopReason: runtime.StopEndTurn},
			}
		}},
		DisableWorkspace: true,
	})
	if err != nil {
		t.Fatalf("Open default reasoning: %v", err)
	}
	defer h.Close()
	if _, err := h.Run(context.Background(), RunInput{Blocks: []ContentBlock{TextBlock("hi")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotDefaultReasoning != ReasoningMedium {
		t.Fatalf("default reasoning = %q, want %q", gotDefaultReasoning, ReasoningMedium)
	}

	pol := permission.DenyOnAsk(permission.NewModePolicy(permission.ModeSupervised))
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
				{Type: runtime.ModelEventDone, StopReason: runtime.StopEndTurn},
			}
		}
	}}

	var jobCheckOutput string
	h, err := Open(context.Background(), Config{
		Provider:       prov,
		Cwd:            ws,
		PermissionMode: ModeStandard,
		Sink: EventSinkFunc(func(ev Event) {
			if ev.Type == EventToolEnd && ev.ToolResult != nil && ev.ToolResult.ToolCallID == "c2" {
				jobCheckOutput = ev.ToolResult.Content
			}
		}),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	res, err := h.Run(context.Background(), RunInput{
		Blocks: []ContentBlock{TextBlock("start server and check jobs")},
	})
	if err != nil || res.StopReason != StopEndTurn {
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
		Provider:       prov,
		Cwd:            ws,
		PermissionMode: ModeStandard,
		Workspace: &WorkspaceConfig{
			ReadOnlyDirs: []string{refDir},
			Shell: &workspace.AgshConfig{
				OutputLimit: 256,
			},
		},
		AgentOptions: []AgentOption{
			WithMaxToolConcurrency(10),
		},
		Sink: EventSinkFunc(func(ev Event) {
			if ev.Type == EventToolEnd && ev.ToolResult != nil && ev.ToolResult.ToolCallID == "r1" {
				readArtifactResult = ev.ToolResult.Content
			}
		}),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	res, err := h.RunText(context.Background(), "env-test", "inspect output")
	if err != nil || res.StopReason != StopEndTurn {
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

	// agsh contract lives directly on Tools -> bash Description.
	for _, want := range []string{"agsh", "POSIX/Bash subset", "virtual job ID", "overflow spills to readable file"} {
		if !strings.Contains(bashDesc, want) {
			t.Fatalf("bash tool description missing %q:\n%s", want, bashDesc)
		}
	}
	if spilledPath == "" {
		t.Fatalf("expected bash output to spill to an artifact path")
	}
	if !strings.Contains(readArtifactResult, "30: row-29-payload-0123456789abcdef") {
		t.Fatalf("expected read tool to read spilled artifact cleanly, got:\n%s", readArtifactResult)
	}
}
