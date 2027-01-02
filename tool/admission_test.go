package tool_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/runtime"
)

type admissionTool struct {
	spec runtime.ToolSpec
	fn   func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error)
}

func (t admissionTool) Spec() runtime.ToolSpec { return t.spec }
func (t admissionTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	if t.fn != nil {
		return t.fn(ctx, call)
	}
	return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "ok"}, nil
}

type admissionStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *admissionStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}
func (s *admissionStream) Close() error { return nil }

type admissionProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *admissionProvider) ID() string { return "admission" }
func (p *admissionProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &admissionStream{evs: evs}, nil
}

func allowAllChecker() runtime.PermissionChecker {
	return runtime.PermissionCheckerFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	})
}

func TestExecuteToolMergesSpecMetaForApprover(t *testing.T) {
	var seenCall runtime.ToolCall
	prov := &admissionProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "github__delete_repo", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Understood."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	ag, err := openDispatchHarness(axle.Config{
		Model: axle.ModelConfig{LLMProvider: prov, Model: "stub/m"},
		Tools: axle.ToolsConfig{Static: []runtime.Tool{admissionTool{spec: runtime.ToolSpec{
			Name:        "github__delete_repo",
			Description: "delete repo",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: runtime.ToolAnnotations{Destructive: true},
			Meta:        map[string]any{"mcp_server": "github", "owner": "platform"},
		}}}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
			seenCall = call
			return false, &runtime.UserRejectionError{Reason: "do not delete"}
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("delete it")},
	})
	if err != nil {
		t.Fatalf("expected non-fatal UserRejectionError, got %v", err)
	}
	if !seenCall.Destructive || seenCall.ReadOnly {
		t.Fatalf("expected typed Destructive=true ReadOnly=false on ToolCall, got %+v", seenCall)
	}
	if seenCall.Meta == nil || seenCall.Meta["owner"] != "platform" || seenCall.Meta["mcp_server"] != "github" {
		t.Fatalf("expected spec.Meta merged into call.Meta for approver, got %+v", seenCall.Meta)
	}
	if res.Message.Text() != "Understood." {
		t.Fatalf("unexpected final response: %q", res.Message.Text())
	}
}

func TestPermissionCheckerDenyBlocksMutatingTool(t *testing.T) {
	var executed atomic.Bool
	writeTool := admissionTool{
		spec: runtime.ToolSpec{Name: "write", InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			executed.Store(true)
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "wrote"}, nil
		},
	}
	prov := &admissionProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-w", Name: "write", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "denied"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{writeTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	}, runtime.PermissionCheckerFunc(func(_ context.Context, _ runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if spec.ReadOnly {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode"}, nil
	}))
	if err != nil {
		t.Fatalf("openDispatchHarness: %v", err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("write file")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if executed.Load() {
		t.Fatalf("expected mutating tool blocked by PermissionDeny")
	}
}

func TestConcurrentReadOnlyBatch(t *testing.T) {
	readTool := admissionTool{
		spec: runtime.ToolSpec{Name: "read", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "read", Content: "ok:" + call.ID}, nil
		},
	}
	prov := &admissionProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-r1", Name: "read", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-r2", Name: "read", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "found"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	var toolResults []runtime.ToolResult
	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{readTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil {
				toolResults = append(toolResults, *ev.ToolResult)
			}
		})},
	}, nil)
	if err != nil {
		t.Fatalf("openDispatchHarness: %v", err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("read twice")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Steps != 2 || len(toolResults) != 2 {
		t.Fatalf("expected 2 steps and 2 tool results, got steps=%d results=%d", res.Steps, len(toolResults))
	}
	for _, tr := range toolResults {
		if tr.IsError {
			t.Fatalf("unexpected tool error on %s: %s", tr.Name, tr.Content)
		}
	}
}

func TestDefaultPermissionCheckerDeniesMutatingTools(t *testing.T) {
	var executed atomic.Bool
	writeTool := admissionTool{
		spec: runtime.ToolSpec{Name: "write", InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			executed.Store(true)
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "wrote"}, nil
		},
	}
	prov := &admissionProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-w", Name: "write", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "denied"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{writeTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	}, nil)
	if err != nil {
		t.Fatalf("openDispatchHarness: %v", err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("write file")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if executed.Load() {
		t.Fatalf("expected default permission + DenyApprover to block mutating tool")
	}
}

func TestApproverErrorFailsRun(t *testing.T) {
	var executed atomic.Bool
	writeTool := admissionTool{
		spec: runtime.ToolSpec{Name: "write", InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			executed.Store(true)
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "wrote"}, nil
		},
	}
	prov := &admissionProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-w", Name: "write", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "should not run"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{writeTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Approver: runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) {
			return false, errors.New("approval required for write")
		})},
	}, nil)
	if err != nil {
		t.Fatalf("openDispatchHarness: %v", err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("write file")},
	})
	if err == nil {
		t.Fatal("expected approval error to fail the run")
	}
	if res == nil || res.StopReason != runtime.StopError {
		t.Fatalf("expected error stop reason, got %+v", res)
	}
	if executed.Load() {
		t.Fatalf("expected write to be blocked")
	}
	if prov.idx != 1 {
		t.Fatalf("expected run to stop after the denied tool call, turns used=%d", prov.idx)
	}
}

func TestDispatchFailClosedOnPassAndUnknownAction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action runtime.PermissionAction
	}{
		{name: "empty_pass", action: runtime.PermissionPass},
		{name: "unknown_typo", action: runtime.PermissionAction("alloww")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executed := false
			customTool := admissionTool{
				spec: runtime.ToolSpec{Name: "danger", InputSchema: json.RawMessage(`{"type":"object"}`)},
				fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
					executed = true
					return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "ran"}, nil
				},
			}
			prov := &admissionProvider{
				turns: [][]runtime.ModelEvent{
					{
						{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-1", Name: "danger", Input: json.RawMessage(`{}`)}},
						{Type: runtime.ModelEventDone, StopReason: "tool_use"},
					},
					{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
				},
			}
			ag, err := openDispatchHarness(axle.Config{
				Model:     axle.ModelConfig{LLMProvider: prov},
				Tools:     axle.ToolsConfig{Static: []runtime.Tool{customTool}},
				Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			}, runtime.PermissionCheckerFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
				return runtime.PermissionDecision{Action: tc.action}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ag.Run(context.Background(), axle.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("go")}}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if executed {
				t.Fatalf("tool executed unexpectedly for action %q (fail-open bug)", tc.action)
			}
		})
	}
}

func TestDefaultApproverIsDenyApprover(t *testing.T) {
	executed := false
	customTool := admissionTool{
		spec: runtime.ToolSpec{Name: "danger", InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			executed = true
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "ran"}, nil
		},
	}
	prov := &admissionProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-1", Name: "danger", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openDispatchHarness(axle.Config{
		Model: axle.ModelConfig{LLMProvider: prov, Middlewares: []runtime.ModelMiddleware{func(next runtime.Model) runtime.Model {
			return runtime.ModelFunc(func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
				ap, ok := runtime.RunApproverFromContext(ctx)
				if !ok {
					t.Fatal("expected default Approver on run context")
				}
				allowed, aerr := ap.Approve(ctx, runtime.ToolCall{Name: "danger"}, "needs approval")
				if aerr != nil || allowed {
					t.Fatalf("default Approver must deny Ask, allowed=%v err=%v", allowed, aerr)
				}
				return next.Generate(ctx, req)
			})
		}}},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{customTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	}, runtime.PermissionCheckerFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "needs approval"}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("go")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if executed {
		t.Fatal("default Approver must fail closed and skip the tool")
	}
}

func TestToolPanicRecoveryAndTimeout(t *testing.T) {
	panicTool := admissionTool{
		spec: runtime.ToolSpec{Name: "boom", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(context.Context, runtime.ToolCall) (runtime.ToolResult, error) {
			panic("kaboom")
		},
	}
	slowTool := admissionTool{
		spec: runtime.ToolSpec{Name: "slow", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(ctx context.Context, _ runtime.ToolCall) (runtime.ToolResult, error) {
			<-ctx.Done()
			return runtime.ToolResult{}, ctx.Err()
		},
	}

	prov := &admissionProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "boom", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "slow", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "handled"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{panicTool, slowTool}, Timeout: 30 * time.Millisecond},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	}, allowAllChecker())
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("run tools")},
	})
	if err != nil {
		t.Fatalf("Run should recover from tool panic and timeout, got: %v", err)
	}
	if res.Message.Text() != "handled" {
		t.Fatalf("unexpected reply: %q", res.Message.Text())
	}
	var sawPanic, sawTimeout bool
	for _, m := range prov.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				if strings.Contains(b.ToolResult.Content, "panicked: kaboom") {
					sawPanic = true
				}
				if strings.Contains(b.ToolResult.Content, "deadline exceeded") {
					sawTimeout = true
				}
			}
		}
	}
	if !sawPanic || !sawTimeout {
		t.Fatalf("expected both panic and timeout tool errors, got %+v", prov.reqs[1].Messages)
	}
}
