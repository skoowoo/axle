package harness

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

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
	if strings.Contains(prov.last.System.StaticPrefix, "<environment>") || strings.Contains(prov.last.System.StaticPrefix, "<workspace_discipline>") {
		t.Fatalf("DisableWorkspace without Cwd should not inject environment or discipline:\n%s", prov.last.System.StaticPrefix)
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
	if !strings.Contains(prov.last.System.StaticPrefix, customCwd) || strings.Contains(prov.last.System.StaticPrefix, "<workspace_discipline>") {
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
