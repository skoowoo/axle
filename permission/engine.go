package permission

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// Rule defines an explicit command permission rule (Allow / Ask / Deny).
// Precedence: explicit Deny > explicit Ask > explicit Allow > Engine default.
type Rule struct {
	Name     string
	Action   runtime.PermissionAction
	Prefix   string
	Category agsh.CommandCategory
	Match    func(agsh.CommandRequest) bool
	Reason   string
}

// PathRule defines an explicit filesystem permission rule (Allow / Ask / Deny).
// Hard Allow and Deny rules are automatically synchronized with the backing
// agsh.PathGuard so file tools, shell redirections, and OS sandboxes stay aligned.
type PathRule struct {
	Name   string
	Action runtime.PermissionAction
	Op     agsh.FileOp
	Path   string
	Match  func(agsh.FileRequest) bool
	Reason string
}

// CommandDecision is the structured verdict of evaluating a resolved shell command.
type CommandDecision struct {
	Action   runtime.PermissionAction `json:"action"`
	Category agsh.CommandCategory     `json:"category,omitempty"`
	Reason   string                   `json:"reason,omitempty"`
	Rule     string                   `json:"rule,omitempty"`
	Scope    string                   `json:"scope,omitempty"`
}

// FileDecision is the structured verdict of evaluating a filesystem access.
type FileDecision struct {
	Action runtime.PermissionAction `json:"action"`
	Reason string                   `json:"reason,omitempty"`
	Rule   string                   `json:"rule,omitempty"`
}

// EngineConfig configures a unified permission Engine.
type EngineConfig struct {
	Cwd            string
	DefaultCommand runtime.PermissionAction // defaults to PermissionAsk when empty
	DefaultWrite   runtime.PermissionAction // defaults to PermissionAsk when empty
	Rules          []Rule
	PathRules      []PathRule
	PathGuard      *agsh.PathGuard
	Classifier     *agsh.Classifier
}

type compiledRule struct {
	name        string
	action      runtime.PermissionAction
	prefix      []string
	prefixWild  bool
	hasCategory bool
	category    agsh.CommandCategory
	match       func(agsh.CommandRequest) bool
	reason      string
}

type engineSnapshot struct {
	defaultCommand runtime.PermissionAction
	defaultWrite   runtime.PermissionAction
	denyRules      []compiledRule
	askRules       []compiledRule
	allowRules     []compiledRule
}

// Engine is Axle's single lock-free, concurrent-safe permission engine governing
// file tools, shell commands/redirections, and MCP/custom Go tools uniformly.
type Engine struct {
	cwd        string
	classifier *agsh.Classifier
	pathGuard  *agsh.PathGuard
	askPaths   *agsh.PathMatcher

	mu   sync.Mutex
	snap atomic.Pointer[engineSnapshot]
}

// NewEngine constructs an Engine from cfg.
func NewEngine(cfg EngineConfig) *Engine {
	absCwd := strings.TrimSpace(cfg.Cwd)
	if absCwd != "" {
		if a, err := filepath.Abs(absCwd); err == nil {
			absCwd = filepath.Clean(a)
		}
	}
	cls := cfg.Classifier
	if cls == nil {
		cls = agsh.DefaultClassifier()
	} else {
		cls = cls.Clone()
	}
	cmdDef := normalizeAction(cfg.DefaultCommand, runtime.PermissionAsk)
	writeDef := normalizeAction(cfg.DefaultWrite, runtime.PermissionAsk)

	root := absCwd
	if cfg.PathGuard != nil && cfg.PathGuard.Root() != "" {
		root = cfg.PathGuard.Root()
	}
	e := &Engine{
		cwd:        absCwd,
		classifier: cls,
		pathGuard:  cfg.PathGuard,
		askPaths:   agsh.NewPathMatcher(root),
	}
	s := &engineSnapshot{
		defaultCommand: cmdDef,
		defaultWrite:   writeDef,
	}
	appendCompiledRules(s, cfg.Rules)
	e.appendPathRules(cfg.PathRules)
	e.snap.Store(s)
	return e
}

func normalizeAction(a, fallback runtime.PermissionAction) runtime.PermissionAction {
	switch a {
	case runtime.PermissionAllow, runtime.PermissionAsk, runtime.PermissionDeny:
		return a
	default:
		return fallback
	}
}

// Classifier returns the Engine's command classifier.
func (e *Engine) Classifier() *agsh.Classifier {
	if e == nil {
		return agsh.DefaultClassifier()
	}
	return e.classifier
}

// PathGuard returns the Engine's underlying agsh.PathGuard (may be nil).
func (e *Engine) PathGuard() *agsh.PathGuard {
	if e == nil {
		return nil
	}
	return e.pathGuard
}

// DefaultCommand returns the fallback verdict when no command rule matches.
func (e *Engine) DefaultCommand() runtime.PermissionAction {
	if e == nil {
		return runtime.PermissionAsk
	}
	return e.snap.Load().defaultCommand
}

// DefaultWrite returns the fallback verdict for workspace file writes when no path rule matches.
func (e *Engine) DefaultWrite() runtime.PermissionAction {
	if e == nil {
		return runtime.PermissionAsk
	}
	return e.snap.Load().defaultWrite
}

// IsReadOnly reports whether this Engine denies writes by default.
func (e *Engine) IsReadOnly() bool {
	return e.DefaultWrite() == runtime.PermissionDeny
}

// SetDefaults atomically updates fallback command and write actions.
func (e *Engine) SetDefaults(cmdDefault, writeDefault runtime.PermissionAction) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	next := cloneEngineSnapshot(e.snap.Load())
	next.defaultCommand = normalizeAction(cmdDefault, next.defaultCommand)
	next.defaultWrite = normalizeAction(writeDefault, next.defaultWrite)
	e.snap.Store(next)
}

// AddRule appends command permission rules (concurrent-safe).
func (e *Engine) AddRule(rules ...Rule) *Engine {
	if e == nil || len(rules) == 0 {
		return e
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	next := cloneEngineSnapshot(e.snap.Load())
	appendCompiledRules(next, rules)
	e.snap.Store(next)
	return e
}

// RemoveRule removes all command rules matching name.
func (e *Engine) RemoveRule(name string) bool {
	if e == nil || name == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.snap.Load()
	next := cloneEngineSnapshot(old)
	var removed bool
	next.denyRules, removed = filterRules(old.denyRules, func(r compiledRule) bool { return r.name == name }, removed)
	next.askRules, removed = filterRules(old.askRules, func(r compiledRule) bool { return r.name == name }, removed)
	next.allowRules, removed = filterRules(old.allowRules, func(r compiledRule) bool { return r.name == name }, removed)
	if removed {
		e.snap.Store(next)
	}
	return removed
}

// RemoveRuleByPrefix removes all command rules whose Name starts with prefix.
func (e *Engine) RemoveRuleByPrefix(prefix string) bool {
	if e == nil || prefix == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.snap.Load()
	next := cloneEngineSnapshot(old)
	var removed bool
	match := func(r compiledRule) bool { return strings.HasPrefix(r.name, prefix) }
	next.denyRules, removed = filterRules(old.denyRules, match, removed)
	next.askRules, removed = filterRules(old.askRules, match, removed)
	next.allowRules, removed = filterRules(old.allowRules, match, removed)
	if removed {
		e.snap.Store(next)
	}
	return removed
}

// AllowCommand adds Allow command prefix rules (e.g. "go test").
func (e *Engine) AllowCommand(prefixes ...string) *Engine {
	return e.addPrefixRules(runtime.PermissionAllow, prefixes)
}

// AskCommand adds Ask command prefix rules.
func (e *Engine) AskCommand(prefixes ...string) *Engine {
	return e.addPrefixRules(runtime.PermissionAsk, prefixes)
}

// DenyCommand adds Deny command prefix rules.
func (e *Engine) DenyCommand(prefixes ...string) *Engine {
	return e.addPrefixRules(runtime.PermissionDeny, prefixes)
}

func (e *Engine) addPrefixRules(action runtime.PermissionAction, prefixes []string) *Engine {
	if e == nil || len(prefixes) == 0 {
		return e
	}
	rules := make([]Rule, 0, len(prefixes))
	for _, p := range prefixes {
		rules = append(rules, Rule{Action: action, Prefix: p})
	}
	return e.AddRule(rules...)
}

// AddPathRule appends filesystem rules (syncing Allow/Deny onto PathGuard and Ask onto askPaths).
func (e *Engine) AddPathRule(rules ...PathRule) *Engine {
	if e == nil || len(rules) == 0 {
		return e
	}
	e.appendPathRules(rules)
	return e
}

// RemovePathRule removes all filesystem rules matching name from both PathGuard
// (Allow/Deny rules) and the Ask path matcher (concurrent-safe).
func (e *Engine) RemovePathRule(name string) bool {
	if e == nil || name == "" {
		return false
	}
	removedPG := e.pathGuard != nil && e.pathGuard.RemoveRule(name)
	removedAsk := e.askPaths != nil && e.askPaths.Remove(name)
	return removedPG || removedAsk
}

func (e *Engine) AllowRead(paths ...string) *Engine {
	return e.addPathOpRules(runtime.PermissionAllow, agsh.FileReadAny, paths)
}
func (e *Engine) AllowWrite(paths ...string) *Engine {
	return e.addPathOpRules(runtime.PermissionAllow, agsh.FileWrite, paths)
}
func (e *Engine) DenyRead(paths ...string) *Engine {
	return e.addPathOpRules(runtime.PermissionDeny, agsh.FileReadAny, paths)
}
func (e *Engine) DenyWrite(paths ...string) *Engine {
	return e.addPathOpRules(runtime.PermissionDeny, agsh.FileWrite, paths)
}
func (e *Engine) AskRead(paths ...string) *Engine {
	return e.addPathOpRules(runtime.PermissionAsk, agsh.FileReadAny, paths)
}
func (e *Engine) AskWrite(paths ...string) *Engine {
	return e.addPathOpRules(runtime.PermissionAsk, agsh.FileWrite, paths)
}

func (e *Engine) addPathOpRules(action runtime.PermissionAction, op agsh.FileOp, paths []string) *Engine {
	if e == nil || len(paths) == 0 {
		return e
	}
	rules := make([]PathRule, 0, len(paths))
	for _, p := range paths {
		rules = append(rules, PathRule{Action: action, Op: op, Path: p})
	}
	return e.AddPathRule(rules...)
}

// EvalCategory returns the effective verdict for a CommandCategory (used for
// non-bash destructive tool gating without probing synthetic shell commands).
func (e *Engine) EvalCategory(cat agsh.CommandCategory) runtime.PermissionAction {
	if e == nil {
		return runtime.PermissionAsk
	}
	s := e.snap.Load()
	for i := range s.denyRules {
		if s.denyRules[i].hasCategory && s.denyRules[i].category == cat && len(s.denyRules[i].prefix) == 0 && s.denyRules[i].match == nil {
			return runtime.PermissionDeny
		}
	}
	for i := range s.askRules {
		if s.askRules[i].hasCategory && s.askRules[i].category == cat && len(s.askRules[i].prefix) == 0 && s.askRules[i].match == nil {
			return runtime.PermissionAsk
		}
	}
	for i := range s.allowRules {
		if s.allowRules[i].hasCategory && s.allowRules[i].category == cat && len(s.allowRules[i].prefix) == 0 && s.allowRules[i].match == nil {
			return runtime.PermissionAllow
		}
	}
	return s.defaultCommand
}

// EvalCommand evaluates a resolved command argv against rules (Deny > Ask > Allow > Default).
func (e *Engine) EvalCommand(req agsh.CommandRequest) CommandDecision {
	if e == nil {
		return CommandDecision{Action: runtime.PermissionAsk, Reason: "no permission engine"}
	}
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return CommandDecision{Action: runtime.PermissionAllow}
	}

	s := e.snap.Load()
	cat, catReason := e.classifier.Classify(req.Argv)
	scope := agsh.ApprovalScope(req.Argv)

	if r, ok := matchCommandRules(s.denyRules, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: r.reason, Rule: r.name}
	}
	if r, ok := matchCommandRules(s.askRules, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchCommandRules(s.allowRules, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}

	switch s.defaultCommand {
	case runtime.PermissionAllow:
		return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: "default allow", Scope: scope}
	case runtime.PermissionDeny:
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: "blocked by policy: " + catReason}
	default:
		return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: catReason, Scope: scope}
	}
}

// EvalFile evaluates a filesystem access against PathGuard (Deny > Allow + workspace bounds),
// Ask path rules, and DefaultWrite.
func (e *Engine) EvalFile(req agsh.FileRequest) FileDecision {
	if e == nil {
		return FileDecision{Action: runtime.PermissionAsk, Reason: "no permission engine"}
	}
	if req.Path == "/dev/null" {
		return FileDecision{Action: runtime.PermissionAllow, Reason: "access to /dev/null"}
	}

	// 1. Hard PathGuard boundary (explicit Deny > explicit Allow > workspace containment).
	var explicitAllow bool
	if e.pathGuard != nil {
		chk := e.pathGuard.Check(req)
		if !chk.Allowed {
			reason := chk.Reason
			if reason == "" {
				reason = "denied by path policy"
			}
			return FileDecision{Action: runtime.PermissionDeny, Reason: reason, Rule: chk.Rule}
		}
		explicitAllow = chk.Explicit
	}

	// 2. Explicit Ask path rules (Deny > Ask > Allow).
	if m, ok := e.askPaths.Match(req); ok {
		return FileDecision{Action: runtime.PermissionAsk, Reason: m.Reason, Rule: m.Name}
	}

	s := e.snap.Load()

	if explicitAllow {
		return FileDecision{Action: runtime.PermissionAllow}
	}
	if req.Op != agsh.FileWrite {
		return FileDecision{Action: runtime.PermissionAllow, Reason: "read file access"}
	}

	switch s.defaultWrite {
	case runtime.PermissionAllow:
		return FileDecision{Action: runtime.PermissionAllow, Reason: "workspace write allowed"}
	case runtime.PermissionDeny:
		return FileDecision{Action: runtime.PermissionDeny, Reason: "read-only policy blocks file write: " + req.Path}
	default:
		return FileDecision{Action: runtime.PermissionAsk, Reason: "file write requires approval: " + req.Path}
	}
}

// Evaluate implements runtime.PermissionPolicy for all tools (delegating bash
// to agsh post-expansion hooks unless running under per-run SuspendApprover).
func (e *Engine) Evaluate(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	return e.evaluateTool(ctx, call, spec, false)
}

// PreFlightPolicy returns a runtime.PermissionPolicy view of e that also evaluates
// bash calls statically pre-flight (used under asynchronous SuspendApprover and
// non-agsh hosts).
func (e *Engine) PreFlightPolicy() runtime.PermissionPolicy {
	return runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		return e.evaluateTool(ctx, call, spec, true)
	})
}

func (e *Engine) evaluateTool(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec, preFlightBash bool) (runtime.PermissionDecision, error) {
	if call.Name == "ask_user" {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	if call.Name == "bash" {
		if preFlightBash || isRunSuspendApprover(ctx) {
			return e.evaluateBashPreFlight(call.Input), nil
		}
		// Delegated to agsh runtime hooks for post-expansion enforcement.
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}

	switch call.Name {
	case "read":
		target := extractPathArg(call.Input)
		if target == "" {
			target = "."
		}
		abs := resolvePolicyPath(e.cwd, target)
		dec := e.EvalFile(agsh.FileRequest{Path: abs, Op: agsh.FileRead, Cwd: e.cwd})
		return runtime.PermissionDecision{Action: dec.Action, Reason: dec.Reason}, nil

	case "edit", "write":
		target := extractPathArg(call.Input)
		if target == "" {
			switch e.DefaultWrite() {
			case runtime.PermissionDeny:
				return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only policy forbids " + call.Name}, nil
			case runtime.PermissionAllow:
				return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
			default:
				return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for " + call.Name}, nil
			}
		}
		abs := resolvePolicyPath(e.cwd, target)
		dec := e.EvalFile(agsh.FileRequest{Path: abs, Op: agsh.FileWrite, Cwd: e.cwd})
		return runtime.PermissionDecision{Action: dec.Action, Reason: dec.Reason}, nil
	}

	if spec.ReadOnly || knownReadOnlyTools[call.Name] {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}

	switch e.DefaultCommand() {
	case runtime.PermissionDeny:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "policy forbids " + call.Name}, nil
	case runtime.PermissionAllow:
		if isDestructiveSpec(spec) {
			act := e.EvalCategory(agsh.CategoryDestructive)
			if act == runtime.PermissionDeny {
				return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "policy forbids destructive tool: " + call.Name}, nil
			}
			if act == runtime.PermissionAsk {
				return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
			}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	default:
		if isDestructiveSpec(spec) {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "destructive tool requires approval: " + call.Name}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
	}
}

// ScriptPlan is the evaluated static AST plan for a bash script.
type ScriptPlan struct {
	Script         string
	ParseError     string
	Overall        runtime.PermissionAction
	Commands       []PlannedCommand
	Redirects      []PlannedRedirect
	HasDynamicCode bool
}

type PlannedCommand struct {
	Argv     []string
	Dynamic  bool
	Decision CommandDecision
}

type PlannedRedirect struct {
	Op       string
	Target   string
	Write    bool
	Dynamic  bool
	Decision *FileDecision
}

// ExplainScript statically inspects script via agsh.Inspect and evaluates every
// extracted command and write redirection against e.
func (e *Engine) ExplainScript(script, cwd string) ScriptPlan {
	if cwd == "" {
		cwd = e.cwd
	}
	ins := agsh.Inspect(e.classifier, script)
	plan := ScriptPlan{
		Script:         script,
		ParseError:     ins.ParseError,
		Overall:        runtime.PermissionAllow,
		HasDynamicCode: ins.HasDynamicCode,
	}
	if ins.ParseError != "" {
		plan.Overall = runtime.PermissionDeny
		return plan
	}
	for _, c := range ins.Commands {
		var dec CommandDecision
		if c.Dynamic && len(c.Argv) > 0 && c.Argv[0] == "<dynamic>" {
			dec = CommandDecision{
				Action:   runtime.PermissionAsk,
				Category: agsh.CategoryUnknown,
				Reason:   "dynamic command name; will be enforced after runtime expansion",
			}
		} else {
			dec = e.EvalCommand(agsh.CommandRequest{Argv: c.Argv, Cwd: cwd})
			if c.Dynamic && dec.Action == runtime.PermissionAllow && !e.classifier.IsAlwaysReadOnly(c.Argv[0]) {
				dec.Action = runtime.PermissionAsk
				dec.Reason = "dynamic arguments on flag-sensitive command; will be enforced after runtime expansion"
			}
		}
		plan.Commands = append(plan.Commands, PlannedCommand{
			Argv:     c.Argv,
			Dynamic:  c.Dynamic,
			Decision: dec,
		})
		plan.Overall = combinePermissionAction(plan.Overall, dec.Action)
	}
	for _, r := range ins.Redirects {
		pr := PlannedRedirect{
			Op:      r.Op,
			Target:  r.Target,
			Write:   r.Write,
			Dynamic: r.Dynamic,
		}
		if r.Write {
			if r.Dynamic {
				d := FileDecision{Action: runtime.PermissionAsk, Reason: "dynamic write redirect; will be enforced at runtime"}
				pr.Decision = &d
				plan.Overall = combinePermissionAction(plan.Overall, runtime.PermissionAsk)
			} else {
				d := e.EvalFile(agsh.FileRequest{Path: r.Target, Op: agsh.FileWrite, Cwd: cwd})
				pr.Decision = &d
				plan.Overall = combinePermissionAction(plan.Overall, d.Action)
			}
		}
		plan.Redirects = append(plan.Redirects, pr)
	}
	return plan
}

func (e *Engine) evaluateBashPreFlight(raw json.RawMessage) runtime.PermissionDecision {
	ro := e.IsReadOnly()
	cmd := strings.TrimSpace(ExtractBashCommand(raw))
	if cmd == "" {
		if ro {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only policy forbids empty bash command"}
		}
		if e.DefaultCommand() == runtime.PermissionAllow {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for bash command"}
	}
	plan := e.ExplainScript(cmd, e.cwd)
	if plan.ParseError != "" {
		if ro {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "read-only policy forbids bash: " + plan.ParseError}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "bash syntax error requires approval: " + plan.ParseError}
	}
	switch plan.Overall {
	case runtime.PermissionAllow:
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}
	case runtime.PermissionDeny:
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstPlanReason(plan, "policy forbids bash command")}
	default:
		if ro {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: firstPlanReason(plan, "read-only policy forbids dynamic or mutating bash command")}
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: firstPlanReason(plan, "requires approval for bash command")}
	}
}

func combinePermissionAction(a, b runtime.PermissionAction) runtime.PermissionAction {
	if a == runtime.PermissionDeny || b == runtime.PermissionDeny {
		return runtime.PermissionDeny
	}
	if a == runtime.PermissionAsk || b == runtime.PermissionAsk {
		return runtime.PermissionAsk
	}
	return runtime.PermissionAllow
}

func firstPlanReason(plan ScriptPlan, fallback string) string {
	for _, c := range plan.Commands {
		if c.Decision.Action == plan.Overall && c.Decision.Reason != "" {
			return c.Decision.Reason
		}
	}
	for _, r := range plan.Redirects {
		if r.Decision != nil && r.Decision.Action == plan.Overall && r.Decision.Reason != "" {
			return r.Decision.Reason
		}
	}
	return fallback
}

// --- Rule compilation and matching helpers ---

func compileRule(r Rule) (compiledRule, bool) {
	cr := compiledRule{
		name:   r.Name,
		action: r.Action,
		match:  r.Match,
		reason: r.Reason,
	}
	prefix := strings.TrimSpace(r.Prefix)
	if prefix != "" {
		tokens := strings.Fields(prefix)
		if len(tokens) > 0 && tokens[len(tokens)-1] == "*" {
			cr.prefixWild = true
			tokens = tokens[:len(tokens)-1]
		}
		cr.prefix = tokens
	}
	if r.Category != 0 {
		cr.hasCategory = true
		cr.category = r.Category
	}
	if len(cr.prefix) == 0 && !cr.hasCategory && cr.match == nil {
		return compiledRule{}, false
	}
	if cr.name == "" {
		switch {
		case prefix != "":
			cr.name = string(r.Action) + ":" + prefix
		case cr.hasCategory:
			cr.name = string(r.Action) + ":category:" + r.Category.String()
		default:
			cr.name = string(r.Action) + ":custom"
		}
	}
	if cr.reason == "" {
		cr.reason = "matched rule " + cr.name
	}
	return cr, true
}

func appendCompiledRules(s *engineSnapshot, rules []Rule) {
	for _, r := range rules {
		cr, ok := compileRule(r)
		if !ok {
			continue
		}
		switch r.Action {
		case runtime.PermissionDeny:
			s.denyRules = append(s.denyRules, cr)
		case runtime.PermissionAsk:
			s.askRules = append(s.askRules, cr)
		case runtime.PermissionAllow:
			s.allowRules = append(s.allowRules, cr)
		}
	}
}

func (e *Engine) appendPathRules(rules []PathRule) {
	var askPatterns []agsh.PathPattern
	for _, r := range rules {
		switch r.Action {
		case runtime.PermissionDeny:
			if e.pathGuard != nil {
				e.pathGuard.AddRule(agsh.PathRule{
					Name:   r.Name,
					Deny:   true,
					Op:     r.Op,
					Path:   r.Path,
					Match:  r.Match,
					Reason: r.Reason,
				})
			}
		case runtime.PermissionAllow:
			if e.pathGuard != nil {
				e.pathGuard.AddRule(agsh.PathRule{
					Name:   r.Name,
					Deny:   false,
					Op:     r.Op,
					Path:   r.Path,
					Match:  r.Match,
					Reason: r.Reason,
				})
			}
		case runtime.PermissionAsk:
			name := r.Name
			if name == "" {
				op := r.Op
				if op == 0 {
					op = agsh.FileAny
				}
				if raw := strings.TrimSpace(r.Path); raw != "" {
					name = "ask:" + op.String() + ":" + raw
				} else {
					name = "ask:" + op.String() + ":custom"
				}
			}
			askPatterns = append(askPatterns, agsh.PathPattern{
				Name:   name,
				Op:     r.Op,
				Path:   r.Path,
				Match:  r.Match,
				Reason: r.Reason,
			})
		}
	}
	if len(askPatterns) > 0 && e.askPaths != nil {
		e.askPaths.Add(askPatterns...)
	}
}

func cloneEngineSnapshot(old *engineSnapshot) *engineSnapshot {
	cp := &engineSnapshot{
		defaultCommand: old.defaultCommand,
		defaultWrite:   old.defaultWrite,
	}
	if len(old.denyRules) > 0 {
		cp.denyRules = append([]compiledRule(nil), old.denyRules...)
	}
	if len(old.askRules) > 0 {
		cp.askRules = append([]compiledRule(nil), old.askRules...)
	}
	if len(old.allowRules) > 0 {
		cp.allowRules = append([]compiledRule(nil), old.allowRules...)
	}
	return cp
}

func filterRules(rules []compiledRule, drop func(compiledRule) bool, removed bool) ([]compiledRule, bool) {
	if len(rules) == 0 {
		return nil, removed
	}
	out := make([]compiledRule, 0, len(rules))
	for _, r := range rules {
		if drop(r) {
			removed = true
			continue
		}
		out = append(out, r)
	}
	return out, removed
}

func matchCommandRules(rules []compiledRule, req agsh.CommandRequest, cat agsh.CommandCategory) (compiledRule, bool) {
	if len(rules) == 0 || len(req.Argv) == 0 {
		return compiledRule{}, false
	}
	argv := req.Argv
	base0 := agsh.CommandBaseName(argv[0])
	var normArgv []string
	normReady := false
	for i := range rules {
		r := &rules[i]
		if r.hasCategory && r.category != cat {
			continue
		}
		if len(r.prefix) > 0 && !matchPrefix(r.prefix, base0, argv) {
			if !normReady {
				normArgv = agsh.NormalizeCommandArgv(argv)
				normReady = true
			}
			if len(normArgv) == 0 || !matchPrefix(r.prefix, base0, normArgv) {
				continue
			}
		}
		if r.match != nil && !r.match(req) {
			continue
		}
		return *r, true
	}
	return compiledRule{}, false
}

func matchPrefix(prefix []string, base0 string, argv []string) bool {
	if len(argv) < len(prefix) {
		return false
	}
	p0 := strings.ToLower(prefix[0])
	if strings.ContainsAny(p0, "*?[") {
		if ok, _ := filepath.Match(p0, base0); !ok {
			return false
		}
	} else if base0 != p0 {
		return false
	}
	for i := 1; i < len(prefix); i++ {
		pat := prefix[i]
		if strings.ContainsAny(pat, "*?[") {
			if ok, _ := filepath.Match(pat, argv[i]); !ok {
				return false
			}
		} else if argv[i] != pat {
			return false
		}
	}
	return true
}

func isRunSuspendApprover(ctx context.Context) bool {
	runAp, ok := runtime.RunApproverFromContext(ctx)
	return ok && runtime.IsSuspendApprover(runAp)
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
