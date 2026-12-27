// Package permission adapts axle's runtime.PermissionPolicy interface to
// four monotonic restriction levels (readonly / supervised / standard / permissive)
// backed by agsh.FileConfig and agsh.PolicyEngine as the single source of truth.
// Whether hitting a soft fence prompts a human or fails closed is controlled
// orthogonally by runtime.Approver.
package permission

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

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
	hardDenyWritePaths = []string{".axle/agsh.json", ".git/hooks", ".git/config", "~/.config/axle"}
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

	agshReadOnlyEngine   = mustBuildModeEngine(ModeReadOnly)
	agshSupervisedEngine = mustBuildModeEngine(ModeSupervised)
	agshStandardEngine   = mustBuildModeEngine(ModeStandard)
	agshPermissiveEngine = mustBuildModeEngine(ModePermissive)
	agshAskEngine        = agshSupervisedEngine
)

// ParseMode parses one of the four built-in restriction levels:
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

// FileConfig returns the canonical agsh.FileConfig preset for mode.
// Callers can customize any field of the returned config and pass it via
// axle.WorkspaceConfig.Shell for fine-grained control.
func FileConfig(mode Mode) (agsh.FileConfig, bool) {
	base := agsh.FileConfig{
		Command: agsh.CommandFileConfig{
			DenyCatastrophicRM: true,
			Deny:               append([]string(nil), hardDenyCommands...),
		},
		Path: agsh.PathFileConfig{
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
		base.Mode = "readonly"
		base.Sandbox.Network = "none"
		return base, true
	case ModeSupervised:
		base.Mode = "ask"
		return base, true
	case ModeStandard:
		base.Mode = "bypass"
		base.Command.AskCategories = []string{"destructive"}
		base.Command.Ask = append([]string(nil), standardAskCmds...)
		return base, true
	case ModePermissive:
		base.Mode = "bypass"
		return base, true
	default:
		return agsh.FileConfig{}, false
	}
}

// ApplyModeToEngine updates a live *agsh.DefaultEngine to match one of the four
// restriction levels while preserving custom user rules, session approvals, and PathGuard rules.
func ApplyModeToEngine(eng *agsh.DefaultEngine, mode Mode) error {
	if eng == nil {
		return nil
	}
	if _, ok := ParseMode(string(mode)); !ok {
		return fmt.Errorf("unknown permission mode: %q", mode)
	}
	eng.RemoveRule("ask:category:destructive")
	for _, p := range standardAskCmds {
		eng.RemoveRule("ask:" + p)
	}
	switch mode {
	case ModeReadOnly:
		eng.SetMode(agsh.ModeReadOnly)
	case ModeSupervised:
		eng.SetMode(agsh.ModeAsk)
	case ModeStandard:
		eng.SetMode(agsh.ModeBypass)
		rules := make([]agsh.Rule, 0, 1+len(standardAskCmds))
		rules = append(rules, agsh.Rule{Action: agsh.Ask, Category: agsh.CategoryDestructive})
		for _, p := range standardAskCmds {
			rules = append(rules, agsh.Rule{Action: agsh.Ask, Prefix: p})
		}
		eng.AddRule(rules...)
	case ModePermissive:
		eng.SetMode(agsh.ModeBypass)
	}
	return nil
}

func mustBuildModeEngine(mode Mode) *agsh.DefaultEngine {
	fc, ok := FileConfig(mode)
	if !ok {
		panic("invalid built-in permission mode: " + string(mode))
	}
	eng, err := fc.BuildPolicy("", "")
	if err != nil {
		panic("build mode policy " + string(mode) + ": " + err.Error())
	}
	return eng
}

// NewModePolicy builds a mode-based PermissionPolicy for non-agsh hosts,
// custom executors, or asynchronous Suspend/Resume pre-checks. For bash calls,
// it delegates static command analysis to agsh.Explain using the mode's preset.
func NewModePolicy(mode Mode) runtime.PermissionPolicy {
	if _, ok := ParseMode(string(mode)); !ok {
		mode = ModeStandard
	}
	return modePolicy{mode: mode}
}

// NewAgshPolicy builds a unified PermissionPolicy backed directly by an agsh.PolicyEngine
// so built-in file tools (read/edit/write) and bash share the exact same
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

func (p agshPolicy) asksOnDestructive() bool {
	if p.eng == nil {
		return true
	}
	dec := p.eng.EvalCommand(agsh.CommandRequest{Argv: []string{"rm", "-rf", "sub"}, Cwd: p.cwd})
	return dec.Action == agsh.Ask
}

func (p agshPolicy) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if call.Name == "ask_user" {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
		if runAp, ok := runtime.RunApproverFromContext(ctx); ok && runtime.IsSuspendApprover(runAp) && p.eng != nil {
			return evaluateBashViaEngine(p.eng, p.cwd, call.Input), nil
		}
		// Delegated to agsh runtime for post-expansion policy + sandbox enforcement.
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if p.eng == nil {
		return modePolicy{mode: ModeSupervised}.Evaluate(ctx, call, spec)
	}

	switch call.Name {
	case "read":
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
		if isDestructiveSpec(spec) && p.asksOnDestructive() {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
		}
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
	if call.Name == "ask_user" {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
		return evaluateBashViaAgsh(m.mode, call.Input), nil
	}
	if m.mode == ModePermissive {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if spec.ReadOnly || knownReadOnlyTools[call.Name] {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if m.mode == ModeReadOnly {
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids " + call.Name}, nil
	}
	if m.mode == ModeStandard {
		if isDestructiveSpec(spec) {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	// ModeSupervised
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

func evaluateBashViaEngine(eng agsh.PolicyEngine, cwd string, raw json.RawMessage) runtime.PermissionDecision {
	roMode := false
	if m, ok := eng.(interface{ Mode() agsh.Mode }); ok && m.Mode() == agsh.ModeReadOnly {
		roMode = true
	}
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		if roMode {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids empty bash command"}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for bash command"}
	}
	exp := agsh.Explain(eng, cmd, cwd)
	if exp.ParseError != "" {
		if roMode {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids bash: " + exp.ParseError}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "bash syntax error requires approval: " + exp.ParseError}
	}
	switch exp.Overall {
	case agsh.Allow:
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}
	case agsh.Deny:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstReason(exp, "policy forbids bash command")}
	default:
		if roMode {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstReason(exp, "read-only mode forbids dynamic or mutating bash command")}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: firstReason(exp, "requires approval for bash command")}
	}
}

func evaluateBashViaAgsh(mode Mode, raw json.RawMessage) runtime.PermissionDecision {
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		if mode == ModeReadOnly {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids empty bash command"}
		}
		if mode == ModePermissive {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for bash command"}
	}

	eng := agshStandardEngine
	switch mode {
	case ModeReadOnly:
		eng = agshReadOnlyEngine
	case ModeSupervised:
		eng = agshSupervisedEngine
	case ModePermissive:
		eng = agshPermissiveEngine
	}
	exp := agsh.Explain(eng, cmd, "")
	if exp.ParseError != "" {
		if mode == ModeReadOnly {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only mode forbids bash: " + exp.ParseError}
		}
		if mode == ModePermissive {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "bash syntax error requires approval: " + exp.ParseError}
	}

	switch exp.Overall {
	case agsh.Allow:
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}
	case agsh.Deny:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstReason(exp, "policy forbids bash command")}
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
