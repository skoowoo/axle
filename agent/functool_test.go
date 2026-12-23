package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agent"
)

func TestFuncToolSchemaAndExecution(t *testing.T) {
	type AddIn struct {
		A int `json:"a" jsonschema:"first number"`
		B int `json:"b" jsonschema:"second number"`
	}
	tl := agent.NewFuncTool("add", "Add two integers", func(_ context.Context, in AddIn) (string, error) {
		return json.Number(string(rune('0' + in.A + in.B))).String(), nil
	}, agent.FuncToolReadOnly())

	sp := tl.Spec()
	if !sp.ReadOnly || sp.Name != "add" {
		t.Fatalf("unexpected spec: %+v", sp)
	}
	if !strings.Contains(string(sp.InputSchema), `"first number"`) {
		t.Fatalf("expected jsonschema tag in schema: %s", sp.InputSchema)
	}
	res, err := tl.Execute(context.Background(), agent.ToolCall{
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
	first := agent.NewFuncTool("ping", "v1", func(_ context.Context, _ Empty) (string, error) {
		return "v1", nil
	}, agent.FuncToolReadOnly())
	override := agent.NewFuncTool("ping", "v2", func(_ context.Context, _ Empty) (string, error) {
		return "v2", nil
	}, agent.FuncToolReadOnly())

	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "done"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithTools(first, override),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("call ping")},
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
		turns: [][]agent.ModelEvent{
			{{Type: agent.ModelEventTextDelta, Delta: "ok"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	// Pure business agent: no workspace tools, project context disabled, wrapping DefaultPromptComposer.
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithPromptComposer(agent.PromptComposerFunc(func(ctx context.Context, s agent.PromptState) (agent.SystemPrompt, error) {
			sp, err := agent.DefaultPromptComposer(ctx, s)
			if err != nil {
				return sp, err
			}
			sp.DynamicSuffix = "Custom suffix"
			return sp, nil
		})),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("hi")},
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
