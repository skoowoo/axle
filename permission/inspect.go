package permission

import (
	"encoding/json"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// ExtractBashCommand extracts the "command" string argument from a bash tool JSON payload.
// Primarily a host/UI helper for rendering or inspecting bash tool calls.
func ExtractBashCommand(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.Command
}

// BashApprovalScopesFromInput is a host/UI helper returning all distinct safe
// session/global approval scopes required by a static bash command or chain (e.g.
// `go build && go test` yields [{Key: "bash:go build", Label: "go build"}, ...]).
// Returns ok=false if the command has syntax errors, dynamic code, write
// redirections, or any unscoped/destructive command.
func BashApprovalScopesFromInput(raw json.RawMessage) ([]runtime.ApprovalScope, bool) {
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		return nil, false
	}
	ins := agsh.Inspect(agsh.DefaultClassifier(), cmd)
	if ins.ParseError != "" || ins.HasDynamicCode || len(ins.Commands) == 0 {
		return nil, false
	}
	for _, r := range ins.Redirects {
		if r.Write {
			return nil, false
		}
	}
	seen := map[string]bool{}
	var scopes []runtime.ApprovalScope
	for _, c := range ins.Commands {
		if c.Category == agsh.CategoryReadOnly {
			continue
		}
		if c.Category == agsh.CategoryDestructive {
			return nil, false
		}
		if c.Scope == "" {
			return nil, false
		}
		k := "bash:" + c.Scope
		if !seen[k] {
			seen[k] = true
			scopes = append(scopes, runtime.ApprovalScope{Key: k, Label: c.Scope})
		}
	}
	if len(scopes) == 0 {
		return nil, false
	}
	return scopes, true
}

// IsDangerousToolCall reports whether a tool call involves destructive or
// high-risk operations (such as rm -rf, git reset --hard, git restore,
// git push --force, or tools with ToolSpec.Annotations.Destructive=true).
func IsDangerousToolCall(call runtime.ToolCall) bool {
	if call.Destructive || (call.Approval != nil && call.Approval.Dangerous) {
		return true
	}
	if call.Name != "bash" {
		return false
	}
	cmd := strings.TrimSpace(ExtractBashCommand(call.Input))
	if cmd == "" {
		return false
	}
	ins := agsh.Inspect(agsh.DefaultClassifier(), cmd)
	if ins.ParseError != "" {
		return false
	}
	for _, c := range ins.Commands {
		if c.Category == agsh.CategoryDestructive {
			return true
		}
	}
	return false
}
