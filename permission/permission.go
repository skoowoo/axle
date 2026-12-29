// Package permission is Axle's single unified permission engine.
//
// It owns all three-way permission decisions (runtime.PermissionAllow /
// PermissionAsk / PermissionDeny), the four built-in presets (readonly /
// supervised / standard / permissive), declarative policy configs, and the
// binary execution hooks plugged into agsh.
//
// Underlying agsh remains a pure execution, sandbox, and shell-fact library
// with zero knowledge of Mode, Ask, or Approver workflows.
package permission

import (
	"context"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// Mode identifies one of Axle's four built-in permission presets.
type Mode string

const (
	// ModeReadOnly allows only read-only tools and read-only commands; all mutations are denied.
	ModeReadOnly Mode = "readonly"
	// ModeSupervised allows read-only operations automatically; writes, mutations, and non-read-only tools trigger Ask.
	ModeSupervised Mode = "supervised"
	// ModeStandard is axle's default 8/10 autonomous workspace baseline; destructive/publishing operations trigger Ask.
	ModeStandard Mode = "standard"
	// ModePermissive allows workspace operations without prompts while keeping minimum hard red lines and OS sandbox.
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

	presetReadOnlyEngine   = mustBuildPresetEngine(ModeReadOnly)
	presetSupervisedEngine = mustBuildPresetEngine(ModeSupervised)
	presetStandardEngine   = mustBuildPresetEngine(ModeStandard)
	presetPermissiveEngine = mustBuildPresetEngine(ModePermissive)
)

// ParseMode parses one of the four built-in preset names:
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

// Preset returns the canonical declarative PolicyConfig for mode.
// Callers can customize any field of the returned config and pass it via
// axle.SafetyConfig.PolicyConfig for fine-grained control.
func Preset(mode Mode) (PolicyConfig, bool) {
	base := PolicyConfig{
		presetMode: mode,
		Command: CommandPolicyConfig{
			DenyCatastrophicRM: true,
			Deny:               append([]string(nil), hardDenyCommands...),
		},
		Path: PathPolicyConfig{
			Root:               ".",
			DenyRead:           append([]string(nil), hardDenyReadPaths...),
			DenyWrite:          append([]string(nil), hardDenyWritePaths...),
			DenySensitivePaths: true,
		},
		Env: agsh.EnvFileConfig{
			NonInteractive: true,
			DenySensitive:  true,
		},
		Sandbox: agsh.SandboxFileConfig{
			Backend: "auto",
			Network: "all",
		},
	}

	switch mode {
	case ModeReadOnly:
		base.Command.Default = string(runtime.PermissionDeny)
		base.Command.AllowCategories = []string{"readonly"}
		base.Path.DefaultWrite = string(runtime.PermissionDeny)
		base.Sandbox.Network = "none"
		return base, true
	case ModeSupervised:
		base.Command.Default = string(runtime.PermissionAsk)
		base.Command.AllowCategories = []string{"readonly"}
		base.Path.DefaultWrite = string(runtime.PermissionAsk)
		return base, true
	case ModeStandard:
		base.Command.Default = string(runtime.PermissionAllow)
		base.Command.AskCategories = []string{"destructive"}
		base.Command.Ask = append([]string(nil), standardAskCmds...)
		base.Path.DefaultWrite = string(runtime.PermissionAllow)
		return base, true
	case ModePermissive:
		base.Command.Default = string(runtime.PermissionAllow)
		base.Path.DefaultWrite = string(runtime.PermissionAllow)
		return base, true
	default:
		return PolicyConfig{}, false
	}
}

// SubAgentPreset returns the autonomous, zero-approval PolicyConfig preset for
// isolated sub-agents: starts from ModeStandard, upgrades all Ask rules to Deny,
// allows broad non-sensitive reads by default (Path.DefaultRead: "allow" with
// sensitive host paths and ~/.config/axle hard-denied; callers may set
// Path.DefaultRead = "deny" for allowlist-only reads), disables outbound network,
// and confines writes strictly to the ephemeral temp workspace (DenyTempWrite: true).
func SubAgentPreset(allowReadPaths ...string) PolicyConfig {
	fc, _ := Preset(ModeStandard)
	fc.Command.DenyCategories = append(fc.Command.DenyCategories, fc.Command.AskCategories...)
	fc.Command.AskCategories = nil
	fc.Command.Deny = append(fc.Command.Deny, fc.Command.Ask...)
	fc.Command.Ask = nil
	fc.Path.DefaultRead = string(runtime.PermissionAllow)
	if len(allowReadPaths) > 0 {
		fc.Path.AllowRead = append([]string(nil), allowReadPaths...)
	}
	fc.Path.DenyRead = append(fc.Path.DenyRead, fc.Path.AskRead...)
	fc.Path.AskRead = nil
	fc.Path.DenyWrite = append(fc.Path.DenyWrite, fc.Path.AskWrite...)
	fc.Path.AskWrite = nil
	fc.Sandbox.Network = "none"
	fc.Sandbox.DenyTempWrite = true
	return fc
}

// LabelForPolicy returns a concise display label for a declarative PolicyConfig
// without reverse-engineering user rules.
func LabelForPolicy(fc PolicyConfig) string {
	cmdDef, okCmd := parseAction(fc.Command.Default)
	if !okCmd {
		cmdDef = runtime.PermissionAsk
	}
	writeDef, okWrite := parseAction(fc.Path.DefaultWrite)
	if !okWrite {
		writeDef = runtime.PermissionAsk
	}
	if cmdDef == runtime.PermissionDeny && writeDef == runtime.PermissionDeny {
		return string(ModeReadOnly)
	}
	return "custom"
}

// applyProtectedPaths enforces Axle's immutable self-protection boundaries on eng
// (workspace policy file, git hooks/config, and ~/.config/axle) regardless of
// whether eng was built from Preset or a custom PolicyConfig.
func applyProtectedPaths(eng *Engine) {
	if eng == nil {
		return
	}
	var rules []PathRule
	for _, p := range hardDenyReadPaths {
		rules = append(rules, PathRule{
			Name:   "deny:read:" + p,
			Action: runtime.PermissionDeny,
			Op:     agsh.FileReadAny,
			Path:   p,
			Reason: "reading " + p + " is denied",
		})
	}
	for _, p := range hardDenyWritePaths {
		rules = append(rules, PathRule{
			Name:   "deny:write:" + p,
			Action: runtime.PermissionDeny,
			Op:     agsh.FileWrite,
			Path:   p,
			Reason: "writing to " + p + " is denied",
		})
	}
	eng.AddPathRule(rules...)
}

func presetRuleKeySet(mode Mode) map[string]bool {
	switch mode {
	case ModeReadOnly, ModeSupervised:
		return map[string]bool{
			"allow:category:" + agsh.CategoryReadOnly.String(): true,
		}
	case ModeStandard:
		m := make(map[string]bool, 1+len(standardAskCmds))
		m["ask:category:"+agsh.CategoryDestructive.String()] = true
		for _, p := range standardAskCmds {
			m["ask:prefix:"+p] = true
		}
		return m
	default:
		return nil
	}
}

// ApplyMode atomically replaces the engine's mode preset baseline rules and
// defaults while preserving all explicit user rules, session approvals, and PathGuard rules.
func (e *Engine) ApplyMode(mode Mode) error {
	if e == nil {
		return nil
	}
	if _, ok := ParseMode(string(mode)); !ok {
		return fmt.Errorf("unknown permission mode: %q", mode)
	}

	switch mode {
	case ModeReadOnly:
		e.setPreset(runtime.PermissionDeny, runtime.PermissionDeny, []CommandRule{{
			Name:     "preset:allow:category:readonly",
			Action:   runtime.PermissionAllow,
			Category: agsh.CategoryReadOnly,
		}})
	case ModeSupervised:
		e.setPreset(runtime.PermissionAsk, runtime.PermissionAsk, []CommandRule{{
			Name:     "preset:allow:category:readonly",
			Action:   runtime.PermissionAllow,
			Category: agsh.CategoryReadOnly,
		}})
	case ModeStandard:
		rules := make([]CommandRule, 0, 1+len(standardAskCmds))
		rules = append(rules, CommandRule{
			Name:     "preset:ask:category:destructive",
			Action:   runtime.PermissionAsk,
			Category: agsh.CategoryDestructive,
		})
		for _, p := range standardAskCmds {
			rules = append(rules, CommandRule{
				Name:   "preset:ask:" + p,
				Action: runtime.PermissionAsk,
				Prefix: p,
			})
		}
		e.setPreset(runtime.PermissionAllow, runtime.PermissionAllow, rules)
	case ModePermissive:
		e.setPreset(runtime.PermissionAllow, runtime.PermissionAllow, nil)
	}
	return nil
}

func mustBuildPresetEngine(mode Mode) *Engine {
	fc, ok := Preset(mode)
	if !ok {
		panic("invalid built-in permission mode: " + string(mode))
	}
	eng, err := fc.BuildEngine("")
	if err != nil {
		panic("build preset engine " + string(mode) + ": " + err.Error())
	}
	// NewModePolicy is workspace-agnostic (used with MemFS or custom Exec);
	// do not confine virtual paths to the process working directory.
	eng.pathGuard = nil
	eng.cwd = ""
	return eng
}

// NewModePolicy returns a PermissionPolicy backed by the preset engine for mode
// (used when workspace/agsh is disabled or a custom Exec is injected).
func NewModePolicy(mode Mode) runtime.PermissionPolicy {
	switch mode {
	case ModeReadOnly:
		return presetReadOnlyEngine.PreFlightPolicy()
	case ModeSupervised:
		return presetSupervisedEngine.PreFlightPolicy()
	case ModePermissive:
		return presetPermissiveEngine.PreFlightPolicy()
	default:
		return presetStandardEngine.PreFlightPolicy()
	}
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
