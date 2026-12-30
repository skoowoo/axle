// Package builtin provides Axle's built-in tools, organized one tool per file:
//   - read.go:       ReadTool (text pagination, image inline, binary detection)
//   - edit.go:       EditTool (unique exact-match single/batch text replacement)
//   - write.go:      WriteTool (file creation/overwrite with size cap)
//   - bash.go:       BashTool (workspace.Exec bridge with ReadOnlyClassifier)
//   - ask_user.go:   AskUserTool (interactive user clarification)
package builtin

import (
	"encoding/json"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

// DefaultWorkspaceTools returns Axle's standard workspace tools backed by fs
// and optional shell executor exec (read, edit, write, and bash when exec != nil).
func DefaultWorkspaceTools(fs workspace.FS, exec workspace.Exec) []runtime.Tool {
	tools := []runtime.Tool{
		&ReadTool{FS: fs},
		&EditTool{FS: fs},
		&WriteTool{FS: fs},
	}
	if exec != nil {
		tools = append(tools, &BashTool{Exec: exec})
	}
	return tools
}

func extractToolPathArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.Path
}
