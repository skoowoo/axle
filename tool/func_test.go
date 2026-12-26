package tool_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

type scriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
}

func (p *scriptProvider) ID() string { return "script" }

func (p *scriptProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) { return nil, nil }

func (p *scriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	idx := len(p.reqs) - 1
	var evs []runtime.ModelEvent
	if idx < len(p.turns) {
		evs = p.turns[idx]
	}
	return &sliceStream{evs: evs}, nil
}

type sliceStream struct {
	evs []runtime.ModelEvent
	idx int
}

func (s *sliceStream) Next() (runtime.ModelEvent, error) {
	if s.idx >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.idx]
	s.idx++
	return ev, nil
}

func (s *sliceStream) Close() error { return nil }

func TestFuncToolSchemaAndExecution(t *testing.T) {
	type AddIn struct {
		A int `json:"a" jsonschema:"first number"`
		B int `json:"b" jsonschema:"second number"`
	}
	tl := tool.NewFuncTool("add", "Add two integers", func(_ context.Context, in AddIn) (string, error) {
		return json.Number(string(rune('0' + in.A + in.B))).String(), nil
	}, tool.FuncToolReadOnly())

	sp := tl.Spec()
	if !sp.ReadOnly || sp.Name != "add" {
		t.Fatalf("unexpected spec: %+v", sp)
	}
	if !strings.Contains(string(sp.InputSchema), `"first number"`) {
		t.Fatalf("expected jsonschema tag in schema: %s", sp.InputSchema)
	}
	res, err := tl.Execute(context.Background(), runtime.ToolCall{
		ID:    "c1",
		Name:  "add",
		Input: json.RawMessage(`{"a":2,"b":3}`),
	})
	if err != nil || res.IsError || res.Content != "5" {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}
}

func TestToolOverrideDeduplicatesSpecs(t *testing.T) {
	type Empty struct{}
	first := tool.NewFuncTool("ping", "v1", func(_ context.Context, _ Empty) (string, error) {
		return "v1", nil
	}, tool.FuncToolReadOnly())
	override := tool.NewFuncTool("ping", "v2", func(_ context.Context, _ Empty) (string, error) {
		return "v2", nil
	}, tool.FuncToolReadOnly())

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := runtime.New(
		runtime.WithProvider(prov),
		runtime.WithTools(first, override),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("call ping")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(prov.reqs[0].Tools) != 1 || prov.reqs[0].Tools[0].Description != "v2" {
		t.Fatalf("expected single overridden tool spec v2, got: %+v", prov.reqs[0].Tools)
	}
	if got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Blocks[0].ToolResult.Content; got != "v2" {
		t.Fatalf("expected overridden tool execution v2, got %q", got)
	}
}

func TestPromptDecoupledFromWorkspaceToolsAndProjectContext(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	// Pure business agent: no workspace tools, project context disabled, wrapping DefaultPromptComposer.
	ag, err := runtime.New(
		runtime.WithProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithPromptComposer(runtime.PromptComposerFunc(func(ctx context.Context, s runtime.PromptState) (runtime.SystemPrompt, error) {
			sp, err := runtime.DefaultPromptComposer(ctx, s)
			if err != nil {
				return sp, err
			}
			sp.DynamicSuffix = "Custom suffix"
			return sp, nil
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sys := prov.reqs[0].System
	if strings.Contains(sys.StaticPrefix, "Explore with glob") {
		t.Fatalf("workspace discipline should not be injected when no workspace tools are registered: %q", sys.StaticPrefix)
	}
	if sys.DynamicSuffix != "Custom suffix" {
		t.Fatalf("unexpected dynamic suffix: %q", sys.DynamicSuffix)
	}
}

func TestFuncToolPropagatesSuspendError(t *testing.T) {
	type WaitIn struct {
		Task string `json:"task"`
	}
	waitTool := tool.NewFuncTool("wait_external", "Suspend until external callback completes", func(_ context.Context, in WaitIn) (string, error) {
		return "", runtime.Suspend("awaiting "+in.Task, nil)
	})

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "wait_external", Input: json.RawMessage(`{"task":"ci-job"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "all green"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := runtime.New(
		runtime.WithProvider(prov),
		runtime.WithTools(waitTool),
		runtime.WithPermissionPolicy(runtime.PermissionPolicyFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("kick off job")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != "suspended" || res.PendingAction == nil {
		t.Fatalf("expected suspended run, got stop=%s pending=%+v", res.StopReason, res.PendingAction)
	}
	if res.PendingAction.Kind != runtime.SuspendKindTool || res.PendingAction.Reason != "awaiting ci-job" {
		t.Fatalf("unexpected pending action: %+v", res.PendingAction)
	}

	res2, err := ag.Resume(context.Background(), runtime.ResumeInput{
		SessionID:  res.SessionID,
		Token:      res.PendingAction.Token,
		ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "wait_external", Content: "passed"},
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res2.PendingAction != nil || res2.Message.Text() != "all green" {
		t.Fatalf("unexpected resumed result: %+v", res2)
	}
}

func TestNewTypedToolOptionsAndRichResult(t *testing.T) {
	type EditNoteIn struct {
		Path string `json:"path" jsonschema:"Note path"`
	}
	tl := tool.NewTypedTool(
		"delete_note",
		"Delete a note and return preview image + touched locations",
		func(_ context.Context, in EditNoteIn) (runtime.ToolResult, error) {
			return runtime.ToolResult{
				Content:   "deleted " + in.Path,
				Blocks:    []runtime.ContentBlock{runtime.TextBlock("deleted"), runtime.ImageBase64Block("image/png", "AQID")},
				Locations: []runtime.Location{{Path: in.Path, Action: "write"}},
				Meta:      map[string]any{"count": 1},
			}, nil
		},
		tool.FuncToolDestructive(),
		tool.FuncToolMeta(map[string]any{"category": "notes"}),
	)

	sp := tl.Spec()
	if sp.ReadOnly {
		t.Fatalf("expected non-readonly spec")
	}
	if dest, _ := sp.Meta["destructiveHint"].(bool); !dest {
		t.Fatalf("expected destructiveHint=true, got %+v", sp.Meta)
	}
	if sp.Meta["category"] != "notes" {
		t.Fatalf("expected custom meta category=notes, got %+v", sp.Meta)
	}

	res, err := tl.Execute(context.Background(), runtime.ToolCall{
		ID:    "call-99",
		Name:  "delete_note",
		Input: json.RawMessage(`{"path":"notes/a.md"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("Execute failed: res=%+v err=%v", res, err)
	}
	if res.ToolCallID != "call-99" || res.Name != "delete_note" {
		t.Fatalf("expected ToolCallID/Name populated, got %+v", res)
	}
	if !res.HasImages() || len(res.Locations) != 1 || res.Locations[0].Path != "notes/a.md" || res.Meta["count"] != 1 {
		t.Fatalf("expected rich ToolResult preserved, got %+v", res)
	}
}
