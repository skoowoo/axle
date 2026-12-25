package permission

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

type Mode string

const (
	ModeBypass   Mode = "bypass"
	ModeSafe     Mode = "safe"
	ModeReadOnly Mode = "readonly"
)

var readOnlyTools = map[string]bool{
	"read":               true,
	"glob":               true,
	"grep":               true,
	"ask_user":           true,
	"load_skill":         true,
	"recall_history":     true,
	"mcp_list_resources": true,
	"mcp_read_resource":  true,
	"mcp_list_prompts":   true,
	"mcp_get_prompt":     true,
}

var (
	agshReadOnlyEngine = agsh.NewEngine(agsh.PolicyConfig{Mode: agsh.ModeReadOnly})
	agshSafeEngine     = agsh.NewEngine(agsh.PolicyConfig{Mode: agsh.ModeSafe})
)

type modePolicy struct {
	mode          Mode
	delegateShell bool
}

// NewModePolicy builds a mode-based PermissionPolicy. For bash calls evaluated before
// execution (e.g. Suspend/Resume or standalone policy tests), it delegates
// command analysis to agsh/policy.Explain.
func NewModePolicy(mode Mode) runtime.PermissionPolicy {
	return modePolicy{mode: mode}
}

// NewModePolicyWithAgshShell builds a mode-based PermissionPolicy for non-shell tools
// while allowing "bash" calls straight through to the agsh runtime, where agsh
// performs post-expansion policy evaluation and invokes the bridged Approver.
func NewModePolicyWithAgshShell(mode Mode) runtime.PermissionPolicy {
	return modePolicy{mode: mode, delegateShell: true}
}

// NewAgshPolicy builds a unified PermissionPolicy backed directly by an agsh.PolicyEngine
// so built-in file tools (read/glob/grep/edit/write) and bash share the exact same
// PathGuard and policy boundaries defined in agsh.FileConfig.
func NewAgshPolicy(eng agsh.PolicyEngine, cwd string) runtime.PermissionPolicy {
	absCwd := strings.TrimSpace(cwd)
	if absCwd != "" {
		if a, err := filepath.Abs(absCwd); err == nil {
			absCwd = filepath.Clean(a)
		}
	}
	return agshPolicy{eng: eng, cwd: absCwd}
}

type agshPolicy struct {
	eng agsh.PolicyEngine
	cwd string
}

func (p agshPolicy) mode() agsh.Mode {
	if m, ok := p.eng.(interface{ Mode() agsh.Mode }); ok {
		return m.Mode()
	}
	return agsh.ModeSafe
}

func (p agshPolicy) Evaluate(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if call.Name == "ask_user" {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
		// Delegated to agsh runtime for post-expansion policy + sandbox enforcement.
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if p.eng == nil {
		return modePolicy{mode: ModeSafe, delegateShell: true}.Evaluate(context.Background(), call, spec)
	}

	switch call.Name {
	case "read", "glob", "grep":
		target := extractPathArg(call.Input)
		if target == "" {
			target = "."
		}
		abs := resolvePolicyPath(p.cwd, target)
		dec := p.eng.EvalFile(agsh.FileRequest{Path: abs, Op: agsh.FileRead, Cwd: p.cwd})
		return verdictFromAgsh(dec), nil

	case "edit", "write":
		target := extractPathArg(call.Input)
		if target == "" {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "missing path for " + call.Name}, nil
		}
		abs := resolvePolicyPath(p.cwd, target)
		dec := p.eng.EvalFile(agsh.FileRequest{Path: abs, Op: agsh.FileWrite, Cwd: p.cwd})
		return verdictFromAgsh(dec), nil
	}

	if spec.ReadOnly || readOnlyTools[call.Name] {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if p.mode() == agsh.ModeReadOnly {
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "readonly policy forbids " + call.Name}, nil
	}
	if p.mode() == agsh.ModeBypass {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if isDestructiveSpec(spec) {
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
	}
	return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
}

func verdictFromAgsh(dec agsh.Decision) runtime.PermissionDecision {
	switch dec.Action {
	case agsh.Allow:
		return runtime.PermissionDecision{Action: runtime.PermissionAllow, Reason: dec.Reason}
	case agsh.Deny:
		reason := dec.Reason
		if reason == "" {
			reason = "denied by agsh path policy"
		}
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: reason}
	default:
		reason := dec.Reason
		if reason == "" {
			reason = "requires approval by agsh path policy"
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: reason}
	}
}

func resolvePolicyPath(cwd, target string) string {
	if filepath.IsAbs(target) || cwd == "" {
		return filepath.Clean(target)
	}
	return filepath.Clean(filepath.Join(cwd, target))
}

func (m modePolicy) Evaluate(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if m.mode == ModeBypass {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if spec.ReadOnly || readOnlyTools[call.Name] {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
		if m.delegateShell {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}
		return evaluateBashViaAgsh(m.mode, call.Input), nil
	}
	if m.mode == ModeReadOnly {
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids " + call.Name}, nil
	}
	if isDestructiveSpec(spec) {
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
	}
	return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
}

func isDestructiveSpec(spec runtime.ToolSpec) bool {
	if spec.Meta == nil {
		return false
	}
	d, _ := spec.Meta["destructiveHint"].(bool)
	return d
}

func evaluateBashViaAgsh(mode Mode, raw json.RawMessage) runtime.PermissionDecision {
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		if mode == ModeReadOnly {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids empty bash command"}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for bash command"}
	}

	eng := agshSafeEngine
	if mode == ModeReadOnly {
		eng = agshReadOnlyEngine
	}
	exp := agsh.Explain(eng, cmd, "")
	if exp.ParseError != "" {
		if mode == ModeReadOnly {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids bash: " + exp.ParseError}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "bash syntax error requires approval: " + exp.ParseError}
	}

	switch exp.Overall {
	case agsh.Allow:
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}
	case agsh.Deny:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstReason(exp, "read-only mode forbids bash command")}
	default:
		if mode == ModeReadOnly {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstReason(exp, "read-only mode forbids dynamic or mutating bash command")}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: firstReason(exp, "requires approval for bash command")}
	}
}

func firstReason(exp agsh.Explanation, fallback string) string {
	for _, c := range exp.Commands {
		if c.Decision.Action != agsh.Allow && c.Decision.Reason != "" {
			return c.Decision.Reason
		}
	}
	for _, r := range exp.Redirects {
		if r.Write {
			return "write redirection requires approval: " + r.Op + " " + r.Target
		}
	}
	return fallback
}

// ExtractBashCommand extracts the "command" string argument from a bash tool JSON payload.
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

// BashApprovalScopeFromInput delegates to agsh/policy to derive a narrow
// session-approval scope (e.g. "bash:go test") for TUI approval bars.
func BashApprovalScopeFromInput(raw json.RawMessage) (key, label string, ok bool) {
	keys, labels, allScoped := BashApprovalScopesFromInput(raw)
	if !allScoped || len(keys) != 1 {
		return "", "", false
	}
	return keys[0], labels[0], true
}

// BashApprovalScopesFromInput returns all distinct safe session/global approval
// scopes required by a static bash command or chain (e.g. `go build && go test`
// yields ["bash:go build", "bash:go test"]). Returns ok=false if the command has
// syntax errors, dynamic code, write redirections, or any unscoped/destructive command.
func BashApprovalScopesFromInput(raw json.RawMessage) (keys, labels []string, ok bool) {
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		return nil, nil, false
	}
	exp := agsh.Explain(agshSafeEngine, cmd, "")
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

// IsDangerousToolCall reports whether a tool call involves destructive or high-risk
// operations (such as rm, git reset --hard, git restore, git push --force, or MCP
// tools annotated with destructiveHint=true).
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
	exp := agsh.Explain(agshSafeEngine, cmd, "")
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

// IsReadOnlyToolCall reports whether a tool call is purely read-only using the
// built-in command classifier.
func IsReadOnlyToolCall(name string, raw json.RawMessage) bool {
	return IsReadOnlyToolCallWithEngine(nil, name, raw)
}

// IsReadOnlyToolCallWithEngine reports whether a tool call is purely read-only
// (safe to group in TUI/headless exploration summaries), honoring any custom
// command.classify entries configured on pol's agsh engine.
func IsReadOnlyToolCallWithEngine(pol agsh.PolicyEngine, name string, raw json.RawMessage) bool {
	if readOnlyTools[name] && name != "ask_user" {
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
