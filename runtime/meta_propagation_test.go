package runtime_test

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

type stubTool struct {
	spec runtime.ToolSpec
}

func (s stubTool) Spec() runtime.ToolSpec { return s.spec }
func (s stubTool) Execute(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "ok"}, nil
}

type oneShotStream struct {
	events []runtime.ModelEvent
	idx    int
}

func (s *oneShotStream) Next() (runtime.ModelEvent, error) {
	if s.idx >= len(s.events) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}
func (s *oneShotStream) Close() error { return nil }

type metaTestProvider struct {
	calls int
}

func (p *metaTestProvider) ID() string { return "stub" }
func (p *metaTestProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *metaTestProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	p.calls++
	if p.calls == 1 {
		return &oneShotStream{events: []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "github__delete_repo", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}}, nil
	}
	return &oneShotStream{events: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "Understood."},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestExecuteToolMergesSpecMetaForApprover(t *testing.T) {
	var seenMeta map[string]any
	ag, err := runtime.New(
		runtime.WithProvider(&metaTestProvider{}),
		runtime.WithModel("stub/m"),
		runtime.WithTools(stubTool{spec: runtime.ToolSpec{
			Name:        "github__delete_repo",
			Description: "delete repo",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Meta:        map[string]any{"destructiveHint": true, "mcp_server": "github"},
		}}),
		runtime.WithApprover(runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
			seenMeta = call.Meta
			return false, &runtime.UserRejectionError{Reason: "do not delete"}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		NoPersist: true,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("delete it")},
	})
	if err != nil {
		t.Fatalf("expected non-fatal UserRejectionError, got %v", err)
	}
	if seenMeta == nil || seenMeta["destructiveHint"] != true || seenMeta["mcp_server"] != "github" {
		t.Fatalf("expected spec.Meta merged into call.Meta for approver, got %+v", seenMeta)
	}
	if res.Message.Text() != "Understood." {
		t.Fatalf("unexpected final response: %q", res.Message.Text())
	}
}
