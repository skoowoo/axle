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
	// CommandPrefixes matches shell "command" arguments via shell AST parsing (e.g. "git status", "go test").
	// For Allow rules, every command in the AST must match an allowed prefix (or be strictly read-only)
	// with no write redirections or command substitutions; for Deny/Ask rules, any matching command triggers.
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
	rule            Rule
	cmdRe           *regexp.Regexp
	absDirs         []string
	cmdPrefixTokens [][]string
	cmdPrefixesRaw  []string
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
		for _, pref := range r.CommandPrefixes {
			trimmed := strings.TrimSpace(pref)
			if trimmed == "" {
				continue
			}
			toks := strings.Fields(trimmed)
			if len(toks) == 0 {
				continue
			}
			cr.cmdPrefixesRaw = append(cr.cmdPrefixesRaw, trimmed)
			cr.cmdPrefixTokens = append(cr.cmdPrefixTokens, toks)
		}
		compiled = append(compiled, cr)
	}
	return &RulePolicy{
		cwd:      absCwd,
		rules:    compiled,
		fallback: fallback,
	}, nil
}

type evalCache struct {
	raw           json.RawMessage
	pathLoaded    bool
	path          string
	cmdLoaded     bool
	cmd           string
	analysisReady bool
	analysis      BashAnalysis
}

func (c *evalCache) getPath() string {
	if !c.pathLoaded {
		c.pathLoaded = true
		c.path = extractPathArg(c.raw)
	}
	return c.path
}

func (c *evalCache) getCommand() string {
	if !c.cmdLoaded {
		c.cmdLoaded = true
		c.cmd = strings.TrimSpace(ExtractBashCommand(c.raw))
	}
	return c.cmd
}

func (c *evalCache) getAnalysis() *BashAnalysis {
	if !c.analysisReady {
		c.analysisReady = true
		c.analysis = AnalyzeBashCommand(c.getCommand())
	}
	return &c.analysis
}

func (p *RulePolicy) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionVerdict, error) {
	isReadOnly := spec.ReadOnly || readOnlyTools[call.Name]
	cache := evalCache{raw: call.Input}

	for i := range p.rules {
		cr := &p.rules[i]
		if cr.matches(p.cwd, call, spec, isReadOnly, &cache) {
			reason := cr.rule.Reason
			if reason == "" && cr.rule.Decision != runtime.PermissionAllow {
				reason = fmt.Sprintf("matched permission rule for tool %s", call.Name)
			}
			return runtime.PermissionVerdict{Decision: cr.rule.Decision, Reason: reason}, nil
		}
	}
	if mp, ok := p.fallback.(modePolicy); ok {
		var cached *BashAnalysis
		if cache.analysisReady {
			cached = &cache.analysis
		}
		return mp.evaluateWithAnalysis(call, spec, cached), nil
	}
	return p.fallback.Evaluate(ctx, call, spec)
}

func (cr *compiledRule) matches(cwd string, call runtime.ToolCall, spec runtime.ToolSpec, isReadOnly bool, cache *evalCache) bool {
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
		rawPath := cache.getPath()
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
	if len(cr.cmdPrefixTokens) > 0 || cr.cmdRe != nil {
		cmd := cache.getCommand()
		if cmd == "" {
			return false
		}
		if len(cr.cmdPrefixTokens) > 0 {
			if !matchCommandPrefixes(r.Decision, cmd, cache.getAnalysis(), cr.cmdPrefixTokens, cr.cmdPrefixesRaw) {
				return false
			}
		}
		if cr.cmdRe != nil && !cr.cmdRe.MatchString(cmd) {
			return false
		}
	}
	return true
}

func extractPathArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if val, ok := extractJSONStringFieldFast(raw, "path"); ok {
		return val
	}
	var payload struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.Path
}

func matchCommandPrefixes(decision runtime.PermissionDecision, cmd string, analysis *BashAnalysis, prefixTokens [][]string, rawPrefixes []string) bool {
	matchesAnyPrefix := func(pc ParsedCommand) bool {
		for _, toks := range prefixTokens {
			if commandMatchesPrefixTokens(pc, toks) {
				return true
			}
		}
		return false
	}

	if decision == runtime.PermissionAllow {
		if !analysis.Valid || analysis.HasUnsafeSyntax || len(analysis.Commands) == 0 {
			return false
		}
		matchedExplicit := false
		for _, pc := range analysis.Commands {
			if matchesAnyPrefix(pc) {
				matchedExplicit = true
				continue
			}
			if !pc.ReadOnly {
				return false
			}
		}
		return matchedExplicit
	}

	// For Deny / Ask rules, match if any parsed command matches any prefix.
	if analysis.Valid && len(analysis.Commands) > 0 {
		for _, pc := range analysis.Commands {
			if matchesAnyPrefix(pc) {
				return true
			}
		}
		return false
	}
	// Fallback when the command fails to parse so Deny/Ask rules still catch malformed prefixes.
	for _, pref := range rawPrefixes {
		if cmd == pref || strings.HasPrefix(cmd, pref+" ") || strings.HasPrefix(cmd, pref+"\t") {
			return true
		}
	}
	return false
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
