package permission

import (
	"encoding/json"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// knownReadOnlyTools lists Axle's built-in read-only tool names used as a
// fallback when no ToolSpec is available (e.g. UI/EventSink grouping) or when a
// custom tool omits ToolSpec.ReadOnly. In Engine.Evaluate, spec.ReadOnly always
// takes priority for arbitrary Go/MCP tools.
var knownReadOnlyTools = map[string]bool{
	"read":           true,
	"ask_user":       true,
	"load_skill":     true,
	"recall_history": true,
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
	ins := agsh.Inspect(agsh.DefaultClassifier(), cmd)
	if ins.ParseError != "" || ins.HasDynamicCode || len(ins.Commands) == 0 {
		return nil, nil, false
	}
	for _, r := range ins.Redirects {
		if r.Write {
			return nil, nil, false
		}
	}
	seen := map[string]bool{}
	for _, c := range ins.Commands {
		if c.Category == agsh.CategoryReadOnly {
			continue
		}
		if c.Category == agsh.CategoryDestructive {
			return nil, nil, false
		}
		if c.Scope == "" {
			return nil, nil, false
		}
		k := "bash:" + c.Scope
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
			labels = append(labels, c.Scope)
		}
	}
	if len(keys) == 0 {
		return nil, nil, false
	}
	return keys, labels, true
}

// IsDangerousToolCall is a host/UI helper reporting whether a tool call involves
// destructive or high-risk operations (such as rm -rf, git reset --hard, git restore,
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

// IsReadOnlyToolCall is a host/UI helper reporting whether a tool call is purely
// read-only using the built-in command classifier.
func IsReadOnlyToolCall(name string, raw json.RawMessage) bool {
	return IsReadOnlyToolCallWithEngine(nil, name, raw)
}

// IsReadOnlyToolCallWithEngine is a host/UI helper reporting whether a tool call is
// purely read-only (safe to group in TUI/headless exploration summaries), honoring
// any custom command.classify entries configured on eng.
func IsReadOnlyToolCallWithEngine(eng *Engine, name string, raw json.RawMessage) bool {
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
	cls := agsh.DefaultClassifier()
	if eng != nil {
		cls = eng.Classifier()
	}
	ins := agsh.Inspect(cls, cmd)
	if ins.ParseError != "" || len(ins.Commands) == 0 {
		return false
	}
	for _, r := range ins.Redirects {
		if r.Write && (r.Dynamic || r.Target != "/dev/null") {
			return false
		}
	}
	for _, c := range ins.Commands {
		if len(c.Argv) == 0 || c.Argv[0] == "<dynamic>" {
			return false
		}
		if c.Category != agsh.CategoryReadOnly {
			return false
		}
		if c.Dynamic && !cls.IsAlwaysReadOnly(c.Argv[0]) {
			return false
		}
	}
	return true
}
