package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// WrapAgent wraps an assembled *runtime.Agent as an isolated, parallel-safe
// runtime.Tool with non-nesting enforcement and usage/event rollup.
// Each invocation opens a new session on the wrapped agent's SessionStore so a
// single *runtime.Agent instance can be safely reused across concurrent calls,
// returning only the final distilled answer to the parent agent. Assemble the
// wrapped agent with an isolated ephemeral store.
func WrapAgent(name, description string, sub *runtime.Agent, readOnly bool) (runtime.Tool, error) {
	if sub == nil {
		return nil, errors.New("tool: subagent is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "subagent"
	}
	description = strings.TrimSpace(description)
	if description == "" {
		description = "Delegate a focused subtask to an isolated sub-agent and return only its concise final result."
	}
	spec := runtime.ToolSpec{
		Name:        name,
		Description: description,
		ReadOnly:    readOnly,
		Annotations: runtime.ToolAnnotations{
			SubAgent:    true,
			Concurrency: runtime.ToolConcurrencyParallel,
		},
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"task": {"type": "string", "description": "Clear, self-contained task description for the sub-agent"},
				"context": {"type": "string", "description": "Optional background context, target paths, or constraints"}
			},
			"required": ["task"]
		}`),
	}
	return &subAgentTool{spec: spec, sub: sub}, nil
}

type subAgentTool struct {
	spec runtime.ToolSpec
	sub  *runtime.Agent
}

func (t *subAgentTool) Spec() runtime.ToolSpec { return t.spec }

func (t *subAgentTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	if runtime.InSubAgent(ctx) {
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       t.spec.Name,
			Content:    "nested sub-agents are not allowed",
			IsError:    true,
		}, nil
	}
	var in struct {
		Task    string `json:"task"`
		Context string `json:"context"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	task := strings.TrimSpace(in.Task)
	if task == "" {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "task is required", IsError: true}, nil
	}

	prompt := task
	if c := strings.TrimSpace(in.Context); c != "" {
		prompt = fmt.Sprintf("Context:\n%s\n\nTask:\n%s", c, task)
	}

	subCtx := runtime.WithSubAgentContext(ctx, t.spec.Name, call.ID)
	res, err := t.sub.Run(subCtx, runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock(prompt)},
	})
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: err.Error(), IsError: true}, nil
	}
	content := strings.TrimSpace(res.Message.Text())
	if content == "" {
		content = fmt.Sprintf("(sub-agent finished with stop_reason=%s)", res.StopReason)
	} else if res.StopReason != "" && res.StopReason != runtime.StopEndTurn {
		content = fmt.Sprintf("[partial result: stop_reason=%s]\n\n%s", res.StopReason, content)
	}
	return runtime.ToolResult{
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
