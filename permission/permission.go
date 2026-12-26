// Package permission adapts axle's runtime.PermissionPolicy interface to
// simple permission modes (ask / readonly / bypass) and to agsh.PolicyEngine
// (the single source of truth for workspace path and shell command rules).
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
	ModeAsk      Mode = "ask"
	ModeReadOnly Mode = "readonly"
)

var (
	agshReadOnlyEngine = agsh.NewEngine(agsh.PolicyConfig{Mode: agsh.ModeReadOnly})
	agshAskEngine      = agsh.NewEngine(agsh.PolicyConfig{Mode: agsh.ModeAsk})
)

// NewModePolicy builds a mode-based PermissionPolicy for non-agsh hosts,
// custom executors, or asynchronous Suspend/Resume pre-checks. For bash calls,
// it delegates static command analysis to agsh.Explain.
func NewModePolicy(mode Mode) runtime.PermissionPolicy {
	return modePolicy{mode: mode}
}

// NewAgshPolicy builds a unified PermissionPolicy backed directly by an agsh.PolicyEngine
// so built-in file tools (read/glob/grep/edit/write) and bash share the exact same
// PathGuard and policy boundaries defined by agsh.
func NewAgshPolicy(eng agsh.PolicyEngine, cwd string) runtime.PermissionPolicy {
	absCwd := strings.TrimSpace(cwd)
	if absCwd != "" {
		if a, err := filepath.Abs(absCwd); err == nil {
			absCwd = filepath.Clean(a)
		}
	}
	return agshPolicy{eng: eng, cwd: absCwd}
}

// DenyOnAsk wraps base so any PermissionAsk verdict is converted to PermissionDeny.
// It guarantees non-interactive execution (such as autonomous sub-agents) never
// prompts for human approval or suspends waiting for confirmation.
func DenyOnAsk(base runtime.PermissionPolicy) runtime.PermissionPolicy {
	return runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if base == nil {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "no permission policy configured"}, nil
		}
		dec, err := base.Evaluate(ctx, call, spec)
		if err != nil {
			return dec, err
		}
		if dec.Action == runtime.PermissionAsk {
			reason := strings.TrimSpace(dec.Reason)
			if reason == "" {
				reason = "interactive approval is disabled"
			}
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: reason}, nil
		}
		return dec, nil
	})
}

type agshPolicy struct {
	eng agsh.PolicyEngine
	cwd string
}

func (p agshPolicy) mode() agsh.Mode {
	if m, ok := p.eng.(interface{ Mode() agsh.Mode }); ok {
		return m.Mode()
	}
	return agsh.ModeAsk
}

func (p agshPolicy) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if call.Name == "ask_user" {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
		// Delegated to agsh runtime for post-expansion policy + sandbox enforcement.
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if p.eng == nil {
		return modePolicy{mode: ModeAsk}.Evaluate(ctx, call, spec)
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

	if spec.ReadOnly || knownReadOnlyTools[call.Name] {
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

type modePolicy struct {
	mode Mode
}

func (m modePolicy) Evaluate(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if m.mode == ModeBypass {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if spec.ReadOnly || knownReadOnlyTools[call.Name] {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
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

func extractPathArg(raw json.RawMessage) string {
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

	eng := agshAskEngine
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
