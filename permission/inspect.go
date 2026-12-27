package permission

import (
	"encoding/json"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

var knownReadOnlyTools = map[string]bool{
	"read":               true,
	"ask_user":           true,
	"load_skill":         true,
	"recall_history":     true,
	"mcp_list_resources": true,
	"mcp_read_resource":  true,
	"mcp_list_prompts":   true,
	"mcp_get_prompt":     true,
}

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
// `go build && go test` yields ["bash:go build", "bash:go test"]). Returns ok=false
// if the command has syntax errors, dynamic code, write redirections, or any
// unscoped/destructive command.
func BashApprovalScopesFromInput(raw json.RawMessage) (keys, labels []string, ok bool) {
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		return nil, nil, false
	}
	exp := agsh.Explain(agshAskEngine, cmd, "")
	if exp.ParseError != "" || exp.HasDynamicCode || len(exp.Commands) == 0 {
		return nil, nil, false
	}
	for _, r := range exp.Redirects {
		if r.Write {
			return nil, nil, false
		}
	}
	seen := map[string]bool{}
	for _, c := range exp.Commands {
		if c.Decision.Category == agsh.CategoryReadOnly {
			continue
		}
		if c.Decision.Category == agsh.CategoryDestructive {
			return nil, nil, false
		}
		s := agsh.ApprovalScope(c.Argv)
		if s == "" {
			return nil, nil, false
		}
		k := "bash:" + s
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
			labels = append(labels, s)
		}
	}
	if len(keys) == 0 {
		return nil, nil, false
	}
	return keys, labels, true
}

// IsDangerousToolCall is a host/UI helper reporting whether a tool call involves
// destructive or high-risk operations (such as rm, git reset --hard, git restore,
// git push --force, or MCP tools annotated with destructiveHint=true).
func IsDangerousToolCall(call runtime.ToolCall) bool {
	if call.Meta != nil {
		if d, ok := call.Meta["destructiveHint"].(bool); ok && d {
			return true
		}
	}
	if call.Name != "bash" {
		return false
	}
	cmd := strings.TrimSpace(ExtractBashCommand(call.Input))
	if cmd == "" {
		return false
	}
	exp := agsh.Explain(agshAskEngine, cmd, "")
	if exp.ParseError != "" {
		return false
	}
	for _, c := range exp.Commands {
		if c.Decision.Category == agsh.CategoryDestructive {
			return true
		}
	}
	return false
}

// IsReadOnlyToolCall is a host/UI helper reporting whether a tool call is purely
// read-only using the built-in command classifier.
func IsReadOnlyToolCall(name string, raw json.RawMessage) bool {
	return IsReadOnlyToolCallWithEngine(nil, name, raw)
}

// IsReadOnlyToolCallWithEngine is a host/UI helper reporting whether a tool call is
// purely read-only (safe to group in TUI/headless exploration summaries), honoring
// any custom command.classify entries configured on pol's agsh engine.
func IsReadOnlyToolCallWithEngine(pol agsh.PolicyEngine, name string, raw json.RawMessage) bool {
	if knownReadOnlyTools[name] && name != "ask_user" {
		return true
	}
	if name != "bash" {
		return false
	}
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		return false
	}
	roEng := agshReadOnlyEngine
	if eng, ok := pol.(*agsh.DefaultEngine); ok && eng != nil {
		if cls := eng.Classifier(); cls != nil {
			roEng = agsh.NewEngine(agsh.PolicyConfig{Mode: agsh.ModeReadOnly, Classifier: cls})
		}
	}
	exp := agsh.Explain(roEng, cmd, "")
	return exp.ParseError == "" && len(exp.Commands) > 0 && exp.Overall == agsh.Allow
}
