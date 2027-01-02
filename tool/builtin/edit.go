package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

const maxEditFileBytes = 8 << 20

type EditTool struct {
	FS workspace.FS
}

func (t *EditTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "edit",
		Description: "Perform targeted text replacements in an existing file. Each old_text must uniquely match. Batch all changes to the same file via edits.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "Path to the file"},
				"old_text": {"type": "string", "description": "Exact unique text to replace"},
				"new_text": {"type": "string", "description": "Replacement text"},
				"edits": {
					"type": "array",
					"items": {
						"type": "object",
						"properties": {
							"old_text": {"type": "string"},
							"new_text": {"type": "string"}
						},
						"required": ["old_text", "new_text"]
					}
				}
			},
			"required": ["path"]
		}`),
	}
}

func (t *EditTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Path    string `json:"path"`
		OldText string `json:"old_text"`
		NewText string `json:"new_text"`
		Edits   []struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		} `json:"edits"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if len(in.Edits) == 0 && in.OldText != "" {
		in.Edits = append(in.Edits, struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		}{OldText: in.OldText, NewText: in.NewText})
	}
	if len(in.Edits) == 0 {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "old_text or edits is required", IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	if t == nil || t.FS == nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "workspace filesystem is not configured", IsError: true}, nil
	}
	resolved, err := workspace.ResolveWrite(t.FS, in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	info, err := t.FS.Stat(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	if info.Size() > maxEditFileBytes {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: "file too large to edit", IsError: true}, nil
	}
	data, err := t.FS.ReadFile(in.Path)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	content := string(data)
	for i, ed := range in.Edits {
		if ed.OldText == "" {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text must not be empty", i+1), IsError: true}, nil
		}
		count := strings.Count(content, ed.OldText)
		if count == 0 {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text not found", i+1), IsError: true}, nil
		}
		if count > 1 {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: fmt.Sprintf("edit %d: old_text matched %d times; make it unique", i+1, count), IsError: true}, nil
		}
		content = strings.Replace(content, ed.OldText, ed.NewText, 1)
	}
	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	if err := t.FS.WriteFile(in.Path, []byte(content), perm); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "edit", Content: err.Error(), IsError: true}, nil
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "edit",
		Content:    fmt.Sprintf("applied %d edit(s) to %s", len(in.Edits), in.Path),
		Locations:  []runtime.Location{{Path: resolved, Action: "write"}},
	}, nil
}

func (t *EditTool) InspectResources(input json.RawMessage) []runtime.ResourceAccess {
	return []runtime.ResourceAccess{{Path: extractToolPathArg(input), Op: runtime.ResourceWrite}}
}
