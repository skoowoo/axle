package permission

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/skoowoo/axle/runtime"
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
	// CommandPrefixes matches shell "command" arguments starting with any trimmed prefix (e.g. "git status", "go test").
	// Note: command matching is a practical guardrail, not an OS-level shell sandbox.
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
	rule    Rule
	cmdRe   *regexp.Regexp
	absDirs []string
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
		compiled = append(compiled, cr)
	}
	return &RulePolicy{
		cwd:      absCwd,
		rules:    compiled,
		fallback: fallback,
	}, nil
}

func (p *RulePolicy) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionVerdict, error) {
	args := parseCallArgs(call.Input)
	isReadOnly := spec.ReadOnly || readOnlyTools[call.Name]

	for _, cr := range p.rules {
		if cr.matches(p.cwd, call, spec, isReadOnly, args) {
			reason := cr.rule.Reason
			if reason == "" && cr.rule.Decision != runtime.PermissionAllow {
				reason = fmt.Sprintf("matched permission rule for tool %s", call.Name)
			}
			return runtime.PermissionVerdict{Decision: cr.rule.Decision, Reason: reason}, nil
		}
	}
	return p.fallback.Evaluate(ctx, call, spec)
}

func (cr compiledRule) matches(cwd string, call runtime.ToolCall, spec runtime.ToolSpec, isReadOnly bool, args map[string]any) bool {
	r := cr.rule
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
		rawPath, _ := args["path"].(string)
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
	if len(r.CommandPrefixes) > 0 || cr.cmdRe != nil {
		cmd, _ := args["command"].(string)
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			return false
		}
		if len(r.CommandPrefixes) > 0 {
			matched := false
			for _, pref := range r.CommandPrefixes {
				pref = strings.TrimSpace(pref)
				if pref == "" {
					continue
				}
				if cmd == pref || strings.HasPrefix(cmd, pref+" ") || strings.HasPrefix(cmd, pref+"\t") {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		if cr.cmdRe != nil && !cr.cmdRe.MatchString(cmd) {
			return false
		}
	}
	return true
}

func parseCallArgs(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func matchAnyGlob(patterns []string, value string) bool {
	for _, pat := range patterns {
		if pat == value || pat == "*" {
			return true
		}
		if ok, _ := filepath.Match(pat, value); ok {
			return true
		}
	}
	return false
}

func resolveRulePath(cwd, p string) string {
	p = strings.TrimSpace(p)
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.Clean(p)
}

func pathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
