package permission

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/skoowoo/axle/runtime"
	agshpolicy "github.com/skoowoo/agsh/policy"
)

type Mode string

const (
	ModeBypass   Mode = "bypass"
	ModeSafe     Mode = "safe"
	ModeReadOnly Mode = "readonly"
)

var readOnlyTools = map[string]bool{
	"read": true,
	"glob": true,
	"grep": true,
}

var (
	agshReadOnlyEngine = agshpolicy.NewEngine(agshpolicy.Config{Mode: agshpolicy.ModeReadOnly})
	agshSafeEngine     = agshpolicy.NewEngine(agshpolicy.Config{Mode: agshpolicy.ModeSafe})
)

type modePolicy struct {
	mode          Mode
	delegateShell bool
}

// New builds a mode-based PermissionPolicy. For bash calls evaluated before
// execution (e.g. Suspend/Resume or standalone policy tests), it delegates
// command analysis to agsh/policy.Explain.
func New(mode Mode) runtime.PermissionPolicy {
	return modePolicy{mode: mode}
}

// NewWithDelegatedShell builds a mode-based PermissionPolicy for non-shell tools
// while allowing "bash" calls straight through to the agsh runtime, where agsh
// performs post-expansion policy evaluation and invokes the bridged Approver.
func NewWithDelegatedShell(mode Mode) runtime.PermissionPolicy {
	return modePolicy{mode: mode, delegateShell: true}
}

func (m modePolicy) Evaluate(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionVerdict, error) {
	if m.mode == ModeBypass {
		return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}, nil
	}
	if spec.ReadOnly || readOnlyTools[call.Name] {
		return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
		if m.delegateShell {
			return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}, nil
		}
		return evaluateBashViaAgsh(m.mode, call.Input), nil
	}
	if m.mode == ModeReadOnly {
		return runtime.PermissionVerdict{Decision: runtime.PermissionDeny, Reason: "read-only mode forbids " + call.Name}, nil
	}
	return runtime.PermissionVerdict{Decision: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
}

func evaluateBashViaAgsh(mode Mode, raw json.RawMessage) runtime.PermissionVerdict {
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		if mode == ModeReadOnly {
			return runtime.PermissionVerdict{Decision: runtime.PermissionDeny, Reason: "read-only mode forbids empty bash command"}
		}
		return runtime.PermissionVerdict{Decision: runtime.PermissionAsk, Reason: "requires approval for bash command"}
	}

	eng := agshSafeEngine
	if mode == ModeReadOnly {
		eng = agshReadOnlyEngine
	}
	exp := agshpolicy.Explain(eng, cmd, "")
	if exp.ParseError != "" {
		if mode == ModeReadOnly {
			return runtime.PermissionVerdict{Decision: runtime.PermissionDeny, Reason: "read-only mode forbids bash: " + exp.ParseError}
		}
		return runtime.PermissionVerdict{Decision: runtime.PermissionAsk, Reason: "bash syntax error requires approval: " + exp.ParseError}
	}

	switch exp.Overall {
	case agshpolicy.Allow:
		return runtime.PermissionVerdict{Decision: runtime.PermissionAllow}
	case agshpolicy.Deny:
		return runtime.PermissionVerdict{Decision: runtime.PermissionDeny, Reason: firstReason(exp, "read-only mode forbids bash command")}
	default:
		if mode == ModeReadOnly {
			return runtime.PermissionVerdict{Decision: runtime.PermissionDeny, Reason: firstReason(exp, "read-only mode forbids dynamic or mutating bash command")}
		}
		return runtime.PermissionVerdict{Decision: runtime.PermissionAsk, Reason: firstReason(exp, "requires approval for bash command")}
	}
}

func firstReason(exp agshpolicy.Explanation, fallback string) string {
	for _, c := range exp.Commands {
		if c.Decision.Action != agshpolicy.Allow && c.Decision.Reason != "" {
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
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		return "", "", false
	}
	exp := agshpolicy.Explain(agshSafeEngine, cmd, "")
	if exp.ParseError != "" || exp.HasDynamicCode || len(exp.Commands) == 0 {
		return "", "", false
	}
	for _, r := range exp.Redirects {
		if r.Write {
			return "", "", false
		}
	}
	var scope string
	for _, c := range exp.Commands {
		if c.Decision.Category == agshpolicy.CategoryReadOnly {
			continue
		}
		s := agshpolicy.ApprovalScope(c.Argv)
		if s == "" {
			return "", "", false
		}
		if scope == "" {
			scope = s
		} else if scope != s {
			return "", "", false
		}
	}
	if scope == "" {
		return "", "", false
	}
	return "bash:" + scope, scope, true
}
