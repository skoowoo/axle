package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type subAgentTool struct {
	spec ToolSpec
	sub  *Agent
}

// NewSubAgentTool wraps an assembled *Agent as a standard agent.Tool.
// Each invocation runs in an isolated ephemeral session (NoPersist: true) so a
// single *Agent instance can be safely reused across concurrent calls, returning
// only the final distilled answer to the parent agent.
func NewSubAgentTool(name, description string, sub *Agent, readOnly bool) (Tool, error) {
	if sub == nil {
		return nil, errors.New("axle: subagent is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "subagent"
	}
	description = strings.TrimSpace(description)
	if description == "" {
		description = "Delegate a focused subtask to an isolated sub-agent and return only its concise final result."
	}
	spec := ToolSpec{
		Name:        name,
		Description: description,
		ReadOnly:    readOnly,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"task": {"type": "string", "description": "Clear, self-contained task description for the sub-agent"},
				"context": {"type": "string", "description": "Optional background context or constraints"}
			},
			"required": ["task"]
		}`),
		Meta: map[string]any{"subagent": true},
	}
	return &subAgentTool{spec: spec, sub: sub}, nil
}

func (t *subAgentTool) Spec() ToolSpec { return t.spec }

func (t *subAgentTool) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	var in struct {
		Task    string `json:"task"`
		Context string `json:"context"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	task := strings.TrimSpace(in.Task)
	if task == "" {
		return ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "task is required", IsError: true}, nil
	}

	prompt := task
	if c := strings.TrimSpace(in.Context); c != "" {
		prompt = fmt.Sprintf("Context:\n%s\n\nTask:\n%s", c, task)
	}

	res, err := t.sub.Run(ctx, RunInput{
		Blocks:    []ContentBlock{TextBlock(prompt)},
		NoPersist: true,
	})
	if err != nil {
		return ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: err.Error(), IsError: true}, nil
	}
	content := strings.TrimSpace(res.Message.Text())
	if content == "" {
		content = fmt.Sprintf("(sub-agent finished with stop_reason=%s)", res.StopReason)
	}
	return ToolResult{
		ToolCallID: call.ID,
		Name:       t.spec.Name,
		Content:    content,
		Meta: map[string]any{
			"steps":      res.Steps,
			"usage":      res.TotalUsage,
			"stopReason": res.StopReason,
		},
	}, nil
}
