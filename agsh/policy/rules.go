package policy

import (
	"path"
	"strings"
)

// Rule defines an explicit command matching rule.
// Prefix is a space-separated token sequence (e.g. "git push", "rm -rf", "go test").
// A rule matches when argv starts with all tokens in Prefix (exact token match,
// with command basename normalization on argv[0]).
type Rule struct {
	Name   string
	Action Action
	Prefix string
	Reason string
}

type compiledRule struct {
	name   string
	action Action
	tokens []string
	reason string
}

// Config configures a DefaultEngine.
type Config struct {
	Mode      Mode
	Rules     []Rule
	PathGuard *PathGuard
}

// DefaultEngine is the standard high-performance policy.Engine implementation.
// Rule precedence: explicit Deny > explicit Ask > explicit Allow > Mode baseline.
// All data structures are immutable after construction (lock-free, zero-alloc hot path).
type DefaultEngine struct {
	mode      Mode
	denyRules []compiledRule
	askRules  []compiledRule
	allowRule []compiledRule
	pathGuard *PathGuard
}

// NewEngine compiles a Config into an immutable, concurrent-safe DefaultEngine.
func NewEngine(cfg Config) *DefaultEngine {
	e := &DefaultEngine{
		mode:      cfg.Mode,
		pathGuard: cfg.PathGuard,
	}
	for _, r := range cfg.Rules {
		toks := strings.Fields(r.Prefix)
		if len(toks) == 0 {
			continue
		}
		cr := compiledRule{
			name:   r.Name,
			action: r.Action,
			tokens: toks,
			reason: r.Reason,
		}
		if cr.name == "" {
			cr.name = r.Action.String() + ":" + r.Prefix
		}
		if cr.reason == "" {
			cr.reason = "matched rule " + cr.name
		}
		switch r.Action {
		case Deny:
			e.denyRules = append(e.denyRules, cr)
		case Ask:
			e.askRules = append(e.askRules, cr)
		case Allow:
			e.allowRule = append(e.allowRule, cr)
		}
	}
	return e
}

// Mode returns the engine's configured Mode.
func (e *DefaultEngine) Mode() Mode { return e.mode }

// PathGuard returns the engine's PathGuard (may be nil).
func (e *DefaultEngine) PathGuard() *PathGuard { return e.pathGuard }

// EvalCommand evaluates a single resolved command invocation.
// Hot path performs 0 heap allocations.
func (e *DefaultEngine) EvalCommand(req CommandRequest) Decision {
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return Decision{Action: Deny, Reason: "empty command"}
	}

	cat, catReason := ClassifyCommand(req.Argv)
	scope := ApprovalScope(req.Argv)

	// 1. Explicit rules always take precedence (Deny > Ask > Allow).
	if r, ok := matchRules(e.denyRules, req.Argv); ok {
		return Decision{Action: Deny, Category: cat, Reason: r.reason, Rule: r.name}
	}
	if r, ok := matchRules(e.askRules, req.Argv); ok {
		return Decision{Action: Ask, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchRules(e.allowRule, req.Argv); ok {
		return Decision{Action: Allow, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}

	// 2. Mode baseline.
	switch e.mode {
	case ModeBypass:
		return Decision{Action: Allow, Category: cat, Reason: "bypass mode", Scope: scope}

	case ModeAllowlist:
		return Decision{Action: Deny, Category: cat, Reason: "not in allowlist: " + req.Argv[0]}

	case ModeReadOnly:
		if cat == CategoryReadOnly {
			return Decision{Action: Allow, Category: cat, Reason: catReason}
		}
		return Decision{Action: Deny, Category: cat, Reason: "readonly mode blocks " + catReason}

	case ModeSafe:
		if cat == CategoryReadOnly {
			return Decision{Action: Allow, Category: cat, Reason: catReason}
		}
		return Decision{Action: Ask, Category: cat, Reason: catReason, Scope: scope}

	default:
		return Decision{Action: Deny, Category: cat, Reason: "unknown policy mode"}
	}
}

// EvalFile evaluates a shell-level filesystem access (redirection, glob, stat).
func (e *DefaultEngine) EvalFile(req FileRequest) Decision {
	// PathGuard enforces workspace root and sensitive paths across all modes.
	if e.pathGuard != nil {
		if act, reason := e.pathGuard.Check(req.Path, req.Op); act != Allow {
			return Decision{Action: act, Reason: reason, Rule: "path_guard"}
		}
	}

	if req.Op != FileWrite {
		return Decision{Action: Allow, Reason: "read file access"}
	}

	// /dev/null writes are always harmless even in readonly mode.
	if req.Path == "/dev/null" {
		return Decision{Action: Allow, Reason: "write to /dev/null"}
	}

	switch e.mode {
	case ModeBypass:
		return Decision{Action: Allow, Reason: "bypass mode write"}
	case ModeReadOnly:
		return Decision{Action: Deny, Reason: "readonly mode blocks file write: " + req.Path}
	case ModeAllowlist:
		return Decision{Action: Deny, Reason: "allowlist mode blocks file write: " + req.Path}
	case ModeSafe:
		return Decision{Action: Ask, Reason: "file write requires approval: " + req.Path}
	default:
		return Decision{Action: Deny, Reason: "unknown policy mode"}
	}
}

func matchRules(rules []compiledRule, argv []string) (compiledRule, bool) {
	if len(rules) == 0 || len(argv) == 0 {
		return compiledRule{}, false
	}
	base0 := commandBaseName(argv[0])
	for i := range rules {
		r := &rules[i]
		if len(argv) < len(r.tokens) {
			continue
		}
		if !matchToken(r.tokens[0], argv[0], base0) {
			continue
		}
		matched := true
		for j := 1; j < len(r.tokens); j++ {
			if !matchArgToken(r.tokens[j], argv[j]) {
				matched = false
				break
			}
		}
		if matched {
			return *r, true
		}
	}
	return compiledRule{}, false
}

func matchToken(pattern, raw, base string) bool {
	if pattern == "*" {
		return true
	}
	if strings.IndexByte(pattern, '/') >= 0 {
		return raw == pattern
	}
	if strings.IndexAny(pattern, "*?") >= 0 {
		ok, _ := path.Match(pattern, base)
		return ok
	}
	return base == pattern
}

func matchArgToken(pattern, arg string) bool {
	if pattern == "*" {
		return true
	}
	if strings.IndexAny(pattern, "*?") >= 0 {
		ok, _ := path.Match(pattern, arg)
		return ok
	}
	return arg == pattern
}
