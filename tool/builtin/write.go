package builtin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

const maxWriteBytes = 8 << 20

type WriteTool struct {
	FS workspace.FS
}

func (t *WriteTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "write",
		Description: "Create a new file or overwrite an existing file with the provided content.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "Path to the file"},
				"content": {"type": "string", "description": "Full file content"}
			},
			"required": ["path", "content"]
		}`),
	}
}

func (t *WriteTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	if t == nil || t.FS == nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: "workspace filesystem is not configured", IsError: true}, nil
	}
	if len(in.Content) > maxWriteBytes {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: "content too large to write", IsError: true}, nil
	}
	resolved, err := workspace.ResolveWrite(t.FS, in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	if err := t.FS.WriteFile(in.Path, []byte(in.Content), 0o644); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "write", Content: err.Error(), IsError: true}, nil
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "write",
		Content:    fmt.Sprintf("wrote %d bytes to %s", len(in.Content), in.Path),
		Locations:  []runtime.Location{{Path: resolved, Action: "write"}},
	}, nil
}

func (t *WriteTool) InspectResources(input json.RawMessage) []runtime.ResourceAccess {
	return []runtime.ResourceAccess{{Path: extractToolPathArg(input), Op: runtime.ResourceWrite}}
}
