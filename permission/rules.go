package permission

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/skoowoo/axle/runtime"
	agshpolicy "github.com/skoowoo/agsh/policy"
)

// Rule defines one declarative permission rule evaluated in order (first match wins).
// All non-empty fields in a Rule must match for the rule to apply.
type Rule struct {
	Decision runtime.PermissionDecision
	Reason   string

	// Tools matches ToolCall.Name by exact name or filepath.Match glob (e.g. "write", "github__*").
	Tools []string
	// MCPServers matches ToolSpec.Meta["mcp_server"] by exact name or glob.
	MCPServers []string
	// ReadOnly matches when ToolSpec.ReadOnly equals *ReadOnly.
	ReadOnly *bool
	// Destructive matches when MCP ToolSpec.Meta["destructiveHint"] equals *Destructive.
	Destructive *bool
	// PathPrefixes matches file path arguments ("path") located under any listed directory prefix.
	PathPrefixes []string
	// CommandPrefixes matches shell "command" arguments via agsh/policy (e.g. "git status", "go test").
	CommandPrefixes []string
	// CommandRegex matches shell "command" arguments against a regular expression.
	CommandRegex string
}

// BoolPtr is a convenience helper for optional *bool fields in Rule.
func BoolPtr(v bool) *bool { return &v }

// AllowTools builds a rule allowing tools matching any pattern.
func AllowTools(patterns ...string) Rule {
	return Rule{Decision: runtime.PermissionAllow, Tools: patterns}
}

// DenyTools builds a rule denying tools matching any pattern.
func DenyTools(reason string, patterns ...string) Rule {
	return Rule{Decision: runtime.PermissionDeny, Reason: reason, Tools: patterns}
}

// AskTools builds a rule requiring approval for tools matching any pattern.
func AskTools(reason string, patterns ...string) Rule {
	return Rule{Decision: runtime.PermissionAsk, Reason: reason, Tools: patterns}
}

type compiledRule struct {
	rule      Rule
	cmdRe     *regexp.Regexp
	absDirs   []string
	agshEng   *agshpolicy.DefaultEngine // compiled agsh/policy engine for CommandPrefixes
	hasCmdPre bool
}

// RulePolicy evaluates ordered declarative Rules and falls back to a base PermissionPolicy.
type RulePolicy struct {
	cwd      string
	rules    []compiledRule
	fallback runtime.PermissionPolicy
}

// NewRulePolicy creates a rule-based PermissionPolicy delegating unmatched calls to fallback
// (defaults to ModeSafe when fallback is nil).
func NewRulePolicy(fallback runtime.PermissionPolicy, cwd string, rules ...Rule) (*RulePolicy, error) {
	if fallback == nil {
		fallback = New(ModeSafe)
	}
	absCwd := cwd
	if absCwd != "" {
		if a, err := filepath.Abs(absCwd); err == nil {
			absCwd = filepath.Clean(a)
		}
	}
	compiled := make([]compiledRule, 0, len(rules))
	for i, r := range rules {
		if r.Decision == "" {
			return nil, fmt.Errorf("permission rule %d: decision is required", i)
		}
		cr := compiledRule{rule: r}
		if r.CommandRegex != "" {
			re, err := regexp.Compile(r.CommandRegex)
			if err != nil {
				return nil, fmt.Errorf("permission rule %d: invalid command regex: %w", i, err)
			}
			cr.cmdRe = re
		}
		for _, p := range r.PathPrefixes {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			cr.absDirs = append(cr.absDirs, resolveRulePath(absCwd, p))
		}
		if len(r.CommandPrefixes) > 0 {
			cr.hasCmdPre = true
			cr.agshEng = buildPrefixEngine(r.Decision, r.CommandPrefixes)
		}
		compiled = append(compiled, cr)
	}
	return &RulePolicy{
		cwd:      absCwd,
		rules:    compiled,
		fallback: fallback,
	}, nil
}

func buildPrefixEngine(dec runtime.PermissionDecision, prefixes []string) *agshpolicy.DefaultEngine {
	var act agshpolicy.Action
	var baseMode agshpolicy.Mode
	switch dec {
	case runtime.PermissionAllow:
		act = agshpolicy.Allow
		baseMode = agshpolicy.ModeReadOnly // allow only if every command matches allow prefix or is readonly
	case runtime.PermissionDeny:
		act = agshpolicy.Deny
		baseMode = agshpolicy.ModeBypass
	default:
		act = agshpolicy.Ask
		baseMode = agshpolicy.ModeBypass
	}
	agRules := make([]agshpolicy.Rule, 0, len(prefixes))
	for _, pref := range prefixes {
		if p := strings.TrimSpace(pref); p != "" {
			agRules = append(agRules, agshpolicy.Rule{Action: act, Prefix: p})
		}
	}
	return agshpolicy.NewEngine(agshpolicy.Config{
		Mode:  baseMode,
		Rules: agRules,
	})
}

func (p *RulePolicy) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionVerdict, error) {
	isReadOnly := spec.ReadOnly || readOnlyTools[call.Name]
	var pathVal, cmdVal string
	var pathLoaded, cmdLoaded bool

	getPath := func() string {
		if !pathLoaded {
			pathLoaded = true
			pathVal = extractPathArg(call.Input)
		}
		return pathVal
	}
	getCmd := func() string {
		if !cmdLoaded {
			cmdLoaded = true
			cmdVal = strings.TrimSpace(ExtractBashCommand(call.Input))
		}
		return cmdVal
	}

	for i := range p.rules {
		cr := &p.rules[i]
		if cr.matches(p.cwd, call, spec, isReadOnly, getPath, getCmd) {
			reason := cr.rule.Reason
			if reason == "" && cr.rule.Decision != runtime.PermissionAllow {
				reason = fmt.Sprintf("matched permission rule for tool %s", call.Name)
			}
			return runtime.PermissionVerdict{Decision: cr.rule.Decision, Reason: reason}, nil
		}
	}
	return p.fallback.Evaluate(ctx, call, spec)
}

func (cr *compiledRule) matches(cwd string, call runtime.ToolCall, spec runtime.ToolSpec, isReadOnly bool, getPath, getCmd func() string) bool {
	r := &cr.rule
	if len(r.Tools) > 0 && !matchAnyGlob(r.Tools, call.Name) {
		return false
	}
	if len(r.MCPServers) > 0 {
		srv, _ := spec.Meta["mcp_server"].(string)
		if srv == "" || !matchAnyGlob(r.MCPServers, srv) {
			return false
		}
	}
	if r.ReadOnly != nil && *r.ReadOnly != isReadOnly {
		return false
	}
	if r.Destructive != nil {
		dest, ok := spec.Meta["destructiveHint"].(bool)
		if !ok || dest != *r.Destructive {
			return false
		}
	}
	if len(cr.absDirs) > 0 {
		rawPath := getPath()
		if strings.TrimSpace(rawPath) == "" {
			return false
		}
		target := resolveRulePath(cwd, rawPath)
		matched := false
		for _, root := range cr.absDirs {
			if pathWithin(root, target) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if cr.hasCmdPre || cr.cmdRe != nil {
		cmd := getCmd()
		if cmd == "" {
			return false
		}
		if cr.hasCmdPre && !matchCommandPrefixesViaAgsh(r.Decision, cr.agshEng, cmd, cwd) {
			return false
		}
		if cr.cmdRe != nil && !cr.cmdRe.MatchString(cmd) {
			return false
		}
	}
	return true
}

func matchCommandPrefixesViaAgsh(dec runtime.PermissionDecision, eng *agshpolicy.DefaultEngine, cmd, cwd string) bool {
	exp := agshpolicy.Explain(eng, cmd, cwd)
	if exp.ParseError != "" || len(exp.Commands) == 0 {
		return false
	}
	switch dec {
	case runtime.PermissionAllow:
		if exp.HasDynamicCode || exp.Overall != agshpolicy.Allow {
			return false
		}
		// Require at least one command to explicitly match a configured prefix
		// so unrelated read-only commands fall through to subsequent rules.
		for _, c := range exp.Commands {
			if c.Decision.Rule != "" {
				return true
			}
		}
		return false
	case runtime.PermissionDeny:
		return exp.Overall == agshpolicy.Deny
	default:
		return exp.Overall == agshpolicy.Ask
	}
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

func resolveRulePath(cwd, p string) string {
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(p)
}

func pathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func matchAnyGlob(patterns []string, value string) bool {
	for _, pat := range patterns {
		if pat == value {
			return true
		}
		if ok, err := filepath.Match(pat, value); err == nil && ok {
			return true
		}
	}
	return false
}
