// Package permission is Axle's single unified permission engine.
//
// It owns all three-way permission decisions (runtime.PermissionAllow /
// PermissionAsk / PermissionDeny), the four built-in modes (readonly /
// supervised / standard / permissive), declarative delta PolicyConfigs, and the
// binary execution hooks plugged into agsh.
//
// Hard filesystem, network, and environment boundaries live in agsh; permission
// never loosens those boundaries and only layers mode/command/approval rules on top.
package permission

import (
	"context"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// Mode identifies one of Axle's four built-in permission levels.
type Mode string

const (
	// ModeReadOnly allows only read-only tools and read-only commands; all mutations are denied.
	ModeReadOnly Mode = "readonly"
	// ModeSupervised allows read-only operations automatically; writes, mutations, and non-read-only tools trigger Ask.
	ModeSupervised Mode = "supervised"
	// ModeStandard is axle's default 8/10 autonomous workspace baseline; destructive/publishing operations trigger Ask.
	ModeStandard Mode = "standard"
	// ModePermissive allows workspace operations without prompts while keeping hard red lines and OS sandbox.
	ModePermissive Mode = "permissive"
)

var (
	hardDenyCommands = []string{
		"sudo", "su", "doas", "runuser",
		"mkfs*", "fdisk", "parted", "diskutil", "dd",
		"shutdown", "reboot", "halt", "poweroff",
	}
	hardDenyReadPaths  = []string{"~/.config/axle"}
	hardDenyWritePaths = []string{".axle/policy.json", ".git/hooks", ".git/config", "~/.config/axle"}
	standardAskCmds    = []string{
		"git push",
		"npm publish",
		"docker push",
		"docker run",
		"docker exec",
		"docker container run",
		"docker container exec",
		"docker compose run",
		"docker compose exec",
		"cargo publish",
	}

	immutableHardDenyRules = buildHardDenyRules()
	standardPresetAskRules = buildStandardPresetAskRules()
)

func buildHardDenyRules() []compiledRule {
	raw := make([]CommandRule, 0, 1+len(hardDenyCommands))
	raw = append(raw, CommandRule{
		Name:   "deny:catastrophic-rm",
		Action: runtime.PermissionDeny,
		Match: func(req agsh.CommandRequest) bool {
			return agsh.IsCatastrophicRM(req.Argv)
		},
		Reason: "catastrophic recursive rm target denied",
	})
	for _, p := range hardDenyCommands {
		raw = append(raw, CommandRule{Action: runtime.PermissionDeny, Prefix: p})
	}
	return compileRuleList(raw)
}

func buildStandardPresetAskRules() []compiledRule {
	raw := make([]CommandRule, 0, 1+len(standardAskCmds))
	raw = append(raw, CommandRule{
		Name:     "preset:ask:category:destructive",
		Action:   runtime.PermissionAsk,
		Category: agsh.CategoryDestructive,
	})
	for _, p := range standardAskCmds {
		raw = append(raw, CommandRule{
			Name:   "preset:ask:" + p,
			Action: runtime.PermissionAsk,
			Prefix: p,
		})
	}
	return compileRuleList(raw)
}

func compileRuleList(raw []CommandRule) []compiledRule {
	out := make([]compiledRule, 0, len(raw))
	for _, r := range raw {
		if cr, ok := compileRule(r); ok {
			out = append(out, cr)
		}
	}
	return out
}

// ParseMode parses one of the four built-in mode names:
// readonly, supervised, standard, or permissive.
func ParseMode(s string) (Mode, bool) {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case ModeReadOnly:
		return ModeReadOnly, true
	case ModeSupervised:
		return ModeSupervised, true
	case ModeStandard:
		return ModeStandard, true
	case ModePermissive:
		return ModePermissive, true
	default:
		return "", false
	}
}

// Preset returns the canonical PolicyConfig starting point for mode.
// Callers can customize any field and pass it via axle.SafetyConfig.PolicyConfig.
func Preset(mode Mode) (PolicyConfig, bool) {
	parsed, ok := ParseMode(string(mode))
	if !ok {
		return PolicyConfig{}, false
	}
	net := "all"
	if parsed == ModeReadOnly {
		net = "none"
	}
	return PolicyConfig{
		Mode: parsed,
		Sandbox: SandboxPolicyConfig{
			Backend: "auto",
			Network: net,
		},
		Path: PathPolicyConfig{
			DefaultRead: "allow",
		},
	}, true
}

// SubAgentPreset returns the autonomous, zero-approval PolicyConfig preset for
// isolated sub-agents: ModeStandard baseline (Ask verdicts fail closed), broad
// non-sensitive reads (DefaultRead: "allow" with sensitive paths hard-denied),
// outbound network disabled ("none"), and writes strictly confined to the
// ephemeral workspace (IsolateWrites: true).
func SubAgentPreset(allowReadPaths ...string) PolicyConfig {
	return PolicyConfig{
		Mode: ModeStandard,
		Sandbox: SandboxPolicyConfig{
			Backend:       "auto",
			Network:       "none",
			IsolateWrites: true,
		},
		Path: PathPolicyConfig{
			DefaultRead: "allow",
			AllowRead:   append([]string(nil), allowReadPaths...),
		},
	}
}

// LabelForPolicy returns a concise display label for a declarative PolicyConfig.
func LabelForPolicy(fc PolicyConfig) string {
	m, err := fc.EffectiveMode()
	if err != nil {
		return "custom"
	}
	return string(m)
}

// ApplyMode atomically switches the engine's active mode baseline while
// preserving all explicit user rules and PathGuard boundaries.
func (e *Engine) ApplyMode(mode Mode) error {
	if e == nil {
		return nil
	}
	parsed, ok := ParseMode(string(mode))
	if !ok {
		return fmt.Errorf("unknown permission mode: %q", mode)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	next := cloneEngineSnapshot(e.snap.Load())
	next.mode = parsed
	next.sessionAllowWrite = false
	e.snap.Store(next)
	return nil
}

// NewModePolicy returns a workspace-agnostic PermissionPolicy for mode.
// Bash is evaluated statically because no agsh hooks are attached.
func NewModePolicy(mode Mode) runtime.PermissionPolicy {
	return NewEngine(EngineConfig{Mode: mode, PreflightShell: true})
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
