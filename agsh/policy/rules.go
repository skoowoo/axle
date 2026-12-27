package policy

import (
	"path"
	"strings"
	"sync"
	"sync/atomic"
)

// Rule defines an explicit command matching rule.
//
// Matching conditions (Prefix, Category, Match) can be used individually or combined
// (all specified conditions must match). A rule with none of Prefix, Category, or
// Match set is ignored.
type Rule struct {
	// Name optionally identifies the rule in Decision.Rule, audit logs, and RemoveRule.
	Name string
	// Action is the verdict applied when the rule matches (Allow, Ask, or Deny).
	Action Action
	// Prefix is a space-separated token sequence (e.g. "git push", "rm -rf *", "go test").
	// A rule matches when argv starts with all tokens in Prefix (with basename normalization
	// on argv[0] and * / ? glob support).
	Prefix string
	// Category optionally matches commands classified as this CommandCategory
	// (e.g. CategoryDestructive, CategoryNetwork). CategoryUnknown means unset.
	Category CommandCategory
	// Match optionally runs a custom predicate against the resolved CommandRequest.
	Match func(CommandRequest) bool
	// Reason is an optional human-readable explanation surfaced in Decision.Reason.
	Reason string
}

type compiledRule struct {
	name        string
	action      Action
	tokens      []string
	hasCategory bool
	category    CommandCategory
	match       func(CommandRequest) bool
	reason      string
}

func compileRule(r Rule) (compiledRule, bool) {
	toks := strings.Fields(r.Prefix)
	hasCat := r.Category != CategoryUnknown
	if len(toks) == 0 && !hasCat && r.Match == nil {
		return compiledRule{}, false
	}
	cr := compiledRule{
		name:        r.Name,
		action:      r.Action,
		tokens:      toks,
		hasCategory: hasCat,
		category:    r.Category,
		match:       r.Match,
		reason:      r.Reason,
	}
	if cr.name == "" {
		switch {
		case len(toks) > 0:
			cr.name = r.Action.String() + ":" + r.Prefix
		case hasCat:
			cr.name = r.Action.String() + ":category:" + r.Category.String()
		default:
			cr.name = r.Action.String() + ":custom"
		}
	}
	if cr.reason == "" {
		cr.reason = "matched rule " + cr.name
	}
	return cr, true
}

// Config configures a DefaultEngine.
type Config struct {
	Mode       Mode
	Rules      []Rule
	Classifier *Classifier // nil uses agsh's built-in command classifier
	PathGuard  *PathGuard
}

type engineSnapshot struct {
	mode       Mode
	denyRules  []compiledRule
	askRules   []compiledRule
	allowRules []compiledRule
}

// DefaultEngine is the standard high-performance policy.Engine implementation.
// Rule precedence: explicit Deny > explicit Ask > explicit Allow > Mode baseline.
//
// Reads (EvalCommand / EvalFile / Mode) are lock-free and zero-allocation via
// copy-on-write snapshots; writes (Allow / Deny / Ask / AddRule / RemoveRule / SetMode)
// are safe for concurrent use at runtime.
type DefaultEngine struct {
	mu         sync.Mutex
	snap       atomic.Pointer[engineSnapshot]
	classifier *Classifier
	pathGuard  atomic.Pointer[PathGuard]
}

// NewEngine compiles a Config into a concurrent-safe DefaultEngine.
func NewEngine(cfg Config) *DefaultEngine {
	cls := builtinClassifier
	if cfg.Classifier != nil {
		cls = cfg.Classifier.Clone()
	}
	s := &engineSnapshot{
		mode: cfg.Mode,
	}
	appendRules(s, cfg.Rules)

	e := &DefaultEngine{
		classifier: cls,
	}
	e.snap.Store(s)
	if cfg.PathGuard != nil {
		e.pathGuard.Store(cfg.PathGuard)
	}
	return e
}

func appendRules(s *engineSnapshot, rules []Rule) {
	for _, r := range rules {
		cr, ok := compileRule(r)
		if !ok {
			continue
		}
		switch r.Action {
		case Deny:
			s.denyRules = append(s.denyRules, cr)
		case Ask:
			s.askRules = append(s.askRules, cr)
		case Allow:
			s.allowRules = append(s.allowRules, cr)
		}
	}
}

func cloneSnapshot(old *engineSnapshot) *engineSnapshot {
	cp := &engineSnapshot{mode: old.mode}
	if len(old.denyRules) > 0 {
		cp.denyRules = make([]compiledRule, len(old.denyRules))
		copy(cp.denyRules, old.denyRules)
	}
	if len(old.askRules) > 0 {
		cp.askRules = make([]compiledRule, len(old.askRules))
		copy(cp.askRules, old.askRules)
	}
	if len(old.allowRules) > 0 {
		cp.allowRules = make([]compiledRule, len(old.allowRules))
		copy(cp.allowRules, old.allowRules)
	}
	return cp
}

// Mode returns the engine's current Mode.
func (e *DefaultEngine) Mode() Mode { return e.snap.Load().mode }

// SetMode atomically updates the engine's baseline Mode at runtime.
func (e *DefaultEngine) SetMode(mode Mode) {
	e.mu.Lock()
	defer e.mu.Unlock()
	next := cloneSnapshot(e.snap.Load())
	next.mode = mode
	e.snap.Store(next)
}

// Classifier returns the engine's Classifier.
func (e *DefaultEngine) Classifier() *Classifier { return e.classifier }

// PathGuard returns the engine's PathGuard (may be nil).
func (e *DefaultEngine) PathGuard() *PathGuard { return e.pathGuard.Load() }

func (e *DefaultEngine) ensurePathGuard() *PathGuard {
	if pg := e.pathGuard.Load(); pg != nil {
		return pg
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if pg := e.pathGuard.Load(); pg != nil {
		return pg
	}
	pg := NewPathGuard(PathGuardConfig{})
	e.pathGuard.Store(pg)
	return pg
}

// AllowRead adds one or more read allowlist path rules at runtime.
func (e *DefaultEngine) AllowRead(paths ...string) *DefaultEngine {
	e.ensurePathGuard().AllowRead(paths...)
	return e
}

// AllowWrite adds one or more write allowlist path rules at runtime.
func (e *DefaultEngine) AllowWrite(paths ...string) *DefaultEngine {
	e.ensurePathGuard().AllowWrite(paths...)
	return e
}

// DenyRead adds one or more read denylist path rules at runtime.
func (e *DefaultEngine) DenyRead(paths ...string) *DefaultEngine {
	e.ensurePathGuard().DenyRead(paths...)
	return e
}

// DenyWrite adds one or more write denylist path rules at runtime.
func (e *DefaultEngine) DenyWrite(paths ...string) *DefaultEngine {
	e.ensurePathGuard().DenyWrite(paths...)
	return e
}

// DenyPath adds one or more read+write denylist path rules at runtime.
func (e *DefaultEngine) DenyPath(paths ...string) *DefaultEngine {
	e.ensurePathGuard().DenyPath(paths...)
	return e
}

// AskRead adds one or more read approval path rules at runtime.
func (e *DefaultEngine) AskRead(paths ...string) *DefaultEngine {
	e.ensurePathGuard().AskRead(paths...)
	return e
}

// AskWrite adds one or more write approval path rules at runtime.
func (e *DefaultEngine) AskWrite(paths ...string) *DefaultEngine {
	e.ensurePathGuard().AskWrite(paths...)
	return e
}

// AddPathRule appends one or more explicit PathRules at runtime.
func (e *DefaultEngine) AddPathRule(rules ...PathRule) *DefaultEngine {
	e.ensurePathGuard().AddRule(rules...)
	return e
}

// RemovePathRule removes all PathRules with the given Name at runtime.
func (e *DefaultEngine) RemovePathRule(name string) bool {
	if pg := e.pathGuard.Load(); pg != nil {
		return pg.RemoveRule(name)
	}
	return false
}

// Allow adds one or more command prefix allow rules at runtime.
func (e *DefaultEngine) Allow(prefixes ...string) *DefaultEngine {
	return e.addPrefixes(Allow, prefixes)
}

// Deny adds one or more command prefix deny rules at runtime.
func (e *DefaultEngine) Deny(prefixes ...string) *DefaultEngine {
	return e.addPrefixes(Deny, prefixes)
}

// Ask adds one or more command prefix ask rules at runtime.
func (e *DefaultEngine) Ask(prefixes ...string) *DefaultEngine {
	return e.addPrefixes(Ask, prefixes)
}

func (e *DefaultEngine) addPrefixes(action Action, prefixes []string) *DefaultEngine {
	if len(prefixes) == 0 {
		return e
	}
	rules := make([]Rule, 0, len(prefixes))
	for _, p := range prefixes {
		rules = append(rules, Rule{Action: action, Prefix: p})
	}
	return e.AddRule(rules...)
}

// AddRule appends one or more explicit rules at runtime.
func (e *DefaultEngine) AddRule(rules ...Rule) *DefaultEngine {
	if len(rules) == 0 {
		return e
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	next := cloneSnapshot(e.snap.Load())
	appendRules(next, rules)
	e.snap.Store(next)
	return e
}

// RemoveRule removes all rules with the given Name (for prefix rules added via
// Allow/Deny/Ask, the default name is "<action>:<prefix>", e.g. "allow:go test").
// Returns true if at least one rule was removed.
func (e *DefaultEngine) RemoveRule(name string) bool {
	if name == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.snap.Load()
	next := &engineSnapshot{mode: old.mode}
	var removed bool
	next.denyRules, removed = filterRules(old.denyRules, name, removed)
	next.askRules, removed = filterRules(old.askRules, name, removed)
	next.allowRules, removed = filterRules(old.allowRules, name, removed)
	if removed {
		e.snap.Store(next)
	}
	return removed
}

func filterRules(rules []compiledRule, name string, removed bool) ([]compiledRule, bool) {
	if len(rules) == 0 {
		return nil, removed
	}
	out := make([]compiledRule, 0, len(rules))
	for _, r := range rules {
		if r.name == name {
			removed = true
			continue
		}
		out = append(out, r)
	}
	return out, removed
}

// EvalCommand evaluates a single resolved command invocation.
// Hot path is lock-free and performs 0 heap allocations.
func (e *DefaultEngine) EvalCommand(req CommandRequest) Decision {
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return Decision{Action: Deny, Reason: "empty command"}
	}

	s := e.snap.Load()
	cat, catReason := e.classifier.Classify(req.Argv)
	scope := ApprovalScope(req.Argv)

	// 1. Explicit rules always take precedence (Deny > Ask > Allow).
	if r, ok := matchRules(s.denyRules, req, cat); ok {
		return Decision{Action: Deny, Category: cat, Reason: r.reason, Rule: r.name}
	}
	if r, ok := matchRules(s.askRules, req, cat); ok {
		return Decision{Action: Ask, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchRules(s.allowRules, req, cat); ok {
		return Decision{Action: Allow, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}

	// 2. Mode baseline.
	switch s.mode {
	case ModeBypass:
		return Decision{Action: Allow, Category: cat, Reason: "bypass mode", Scope: scope}

	case ModeAllowlist:
		return Decision{Action: Deny, Category: cat, Reason: "not in allowlist: " + req.Argv[0]}

	case ModeReadOnly:
		if cat == CategoryReadOnly {
			return Decision{Action: Allow, Category: cat, Reason: catReason}
		}
		return Decision{Action: Deny, Category: cat, Reason: "readonly mode blocks " + catReason}

	case ModeAsk:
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
	// PathGuard enforces explicit path rules (Deny > Ask > Allow) and workspace bounds.
	if pg := e.pathGuard.Load(); pg != nil {
		dec, explicit := pg.Eval(req)
		if explicit || dec.Action != Allow {
			return dec
		}
	}

	if req.Op != FileWrite {
		return Decision{Action: Allow, Reason: "read file access"}
	}

	// /dev/null writes are always harmless even in readonly mode.
	if req.Path == "/dev/null" {
		return Decision{Action: Allow, Reason: "write to /dev/null"}
	}

	switch e.snap.Load().mode {
	case ModeBypass:
		return Decision{Action: Allow, Reason: "bypass mode write"}
	case ModeReadOnly:
		return Decision{Action: Deny, Reason: "readonly mode blocks file write: " + req.Path}
	case ModeAllowlist:
		return Decision{Action: Deny, Reason: "allowlist mode blocks file write: " + req.Path}
	case ModeAsk:
		return Decision{Action: Ask, Reason: "file write requires approval: " + req.Path}
	default:
		return Decision{Action: Deny, Reason: "unknown policy mode"}
	}
}

func matchRules(rules []compiledRule, req CommandRequest, cat CommandCategory) (compiledRule, bool) {
	if len(rules) == 0 || len(req.Argv) == 0 {
		return compiledRule{}, false
	}
	argv := req.Argv
	base0 := commandBaseName(argv[0])
	var normArgv []string
	normReady := false
	for i := range rules {
		r := &rules[i]
		if r.hasCategory && r.category != cat {
			continue
		}
		if len(r.tokens) > 0 {
			if !matchPrefixTokens(r.tokens, argv, base0) {
				if len(r.tokens) < 2 {
					continue
				}
				if !normReady {
					normArgv = normalizePrefixArgv(base0, argv)
					normReady = true
				}
				if len(normArgv) == 0 || !matchPrefixTokens(r.tokens, normArgv, base0) {
					continue
				}
			}
		}
		if r.match != nil && !r.match(req) {
			continue
		}
		return *r, true
	}
	return compiledRule{}, false
}

func matchPrefixTokens(tokens, argv []string, base0 string) bool {
	if len(argv) < len(tokens) {
		return false
	}
	if !matchToken(tokens[0], argv[0], base0) {
		return false
	}
	for j := 1; j < len(tokens); j++ {
		if !matchArgToken(tokens[j], argv[j]) {
			return false
		}
	}
	return true
}

// normalizePrefixArgv strips leading global/group flags before subcommands for
// well-known multi-subcommand CLIs (docker, git, npm) so prefix rules like
// "docker run", "docker compose exec", "git push", or "npm publish" cannot be
// bypassed by inserting global flags (e.g. "docker --context prod exec ...",
// "docker compose -f a.yml exec ...", "git -C repo push", "npm --prefix p publish").
// Returns nil on the fast path when no normalization is needed.
func normalizePrefixArgv(base0 string, argv []string) []string {
	if len(argv) < 3 {
		return nil
	}
	args := argv[1:]
	switch base0 {
	case "docker":
		sub, rest := dockerSubcommand(args)
		if sub == "" {
			return nil
		}
		switch sub {
		case "compose", "container", "image", "volume", "network", "system", "buildx", "builder", "context", "swarm":
			action, actionArgs := dockerActionWithArgs(rest)
			if action != "" && (len(args) != 1+len(rest) || len(rest) != 1+len(actionArgs)) {
				out := make([]string, 0, 3+len(actionArgs))
				out = append(out, argv[0], sub, action)
				out = append(out, actionArgs...)
				return out
			}
		}
		if len(args) != 1+len(rest) {
			out := make([]string, 0, 2+len(rest))
			out = append(out, argv[0], sub)
			out = append(out, rest...)
			return out
		}
		return nil

	case "git":
		if !strings.HasPrefix(args[0], "-") {
			return nil
		}
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				return nil
			}
			if strings.HasPrefix(a, "-") {
				switch a {
				case "-C", "--git-dir", "--work-tree", "-c", "--config-env", "--exec-path", "--namespace", "--super-prefix":
					i++
				}
				continue
			}
			out := make([]string, 0, 1+len(args)-i)
			out = append(out, argv[0])
			out = append(out, args[i:]...)
			return out
		}
		return nil

	case "npm":
		if !strings.HasPrefix(args[0], "-") {
			return nil
		}
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				return nil
			}
			if strings.HasPrefix(a, "-") {
				switch a {
				case "--prefix", "-C", "--workspace", "-w", "--registry", "--userconfig", "--cache", "--loglevel":
					i++
				}
				continue
			}
			out := make([]string, 0, 1+len(args)-i)
			out = append(out, argv[0])
			out = append(out, args[i:]...)
			return out
		}
		return nil
	}
	return nil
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
