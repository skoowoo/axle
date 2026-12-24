package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
)

func TestSubAgentToolRunsInIsolatedContext(t *testing.T) {
	subProv := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{{Type: agent.ModelEventTextDelta, Delta: "Distilled finding: 3 open issues."}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	subAgent, err := agent.New(
		agent.WithProvider(subProv),
		agent.WithProjectContext(nil),
		agent.WithMaxSteps(8),
		agent.WithInstructions("Return only concise bullet points."),
	)
	if err != nil {
		t.Fatal(err)
	}
	researchTool, err := agent.NewSubAgentTool(
		"researcher",
		"Investigate topics in an isolated context",
		subAgent,
		true,
	)
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "sub-1",
					Name:  "researcher",
					Input: json.RawMessage(`{"task":"check open issues"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "Summary delivered."}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	parent, err := agent.New(
		agent.WithProvider(parentProv),
		agent.WithProjectContext(nil),
		agent.WithTools(researchTool),
		agent.WithPermissionPolicy(permission.New(permission.ModeSafe)),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := parent.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("delegate research")},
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
