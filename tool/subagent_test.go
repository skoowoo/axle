package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

func TestSubAgentToolRunsInIsolatedContext(t *testing.T) {
	subProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "Distilled finding: 3 open issues."}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	subAgent, err := runtime.New(
		runtime.WithProvider(subProv),
		runtime.WithProjectContext(nil),
		runtime.WithMaxSteps(8),
		runtime.WithInstructions("Return only concise bullet points."),
	)
	if err != nil {
		t.Fatal(err)
	}
	researchTool, err := tool.NewSubAgentTool(
		"researcher",
		"Investigate topics in an isolated context",
		subAgent,
		true,
	)
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "sub-1",
					Name:  "researcher",
					Input: json.RawMessage(`{"task":"check open issues"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "Summary delivered."}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	parent, err := runtime.New(
		runtime.WithProvider(parentProv),
		runtime.WithProjectContext(nil),
		runtime.WithTools(researchTool),
		runtime.WithPermissionPolicy(permission.NewModePolicy(permission.ModeSafe)),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := parent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("delegate research")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 2 || res.Message.Text() != "Summary delivered." {
		t.Fatalf("unexpected parent result: %+v", res)
	}
	foundSub := false
	for _, m := range parentProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && strings.Contains(b.ToolResult.Content, "Distilled finding: 3 open issues.") {
				foundSub = true
			}
		}
	}
	if !foundSub {
		t.Fatalf("parent did not receive subagent distilled result: %+v", parentProv.reqs[1].Messages)
	}
}
