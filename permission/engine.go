package permission

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// Rule defines an explicit command permission rule (Allow / Ask / Deny).
// Precedence: explicit Deny > explicit Ask > explicit Allow > Engine default.
type CommandRule struct {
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
	DefaultRead    runtime.PermissionAction // defaults to PermissionAllow when empty (outside root + allow_read)
	DefaultWrite   runtime.PermissionAction // defaults to PermissionAsk when empty
	CommandRules   []CommandRule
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
	defaultRead    runtime.PermissionAction
	defaultWrite   runtime.PermissionAction
	// Explicit user/policy rules (preserved intact across ApplyMode transitions).
	denyRules  []compiledRule
	askRules   []compiledRule
	allowRules []compiledRule
	// Mode preset baseline rules (replaced atomically by ApplyMode).
	presetDeny  []compiledRule
	presetAsk   []compiledRule
	presetAllow []compiledRule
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
	readDef := normalizeAction(cfg.DefaultRead, runtime.PermissionAllow)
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
		defaultRead:    readDef,
		defaultWrite:   writeDef,
	}
	appendCompiledRules(s, cfg.CommandRules)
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

// DefaultRead returns the fallback verdict for file reads outside workspace roots when no path rule matches.
func (e *Engine) DefaultRead() runtime.PermissionAction {
	if e == nil {
		return runtime.PermissionAllow
	}
	return e.snap.Load().defaultRead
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

// AddCommandRule appends command permission rules (concurrent-safe).
func (e *Engine) AddCommandRule(rules ...CommandRule) *Engine {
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

// RemoveCommandRule removes all command rules matching name.
func (e *Engine) RemoveCommandRule(name string) bool {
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

// RemoveCommandRuleByPrefix removes all command rules whose Name starts with prefix.
func (e *Engine) RemoveCommandRuleByPrefix(prefix string) bool {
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
	rules := make([]CommandRule, 0, len(prefixes))
	for _, p := range prefixes {
		rules = append(rules, CommandRule{Action: action, Prefix: p})
	}
	return e.AddCommandRule(rules...)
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

// setPreset atomically replaces the engine's mode preset baseline rules and
// defaults while preserving all explicit user rules intact.
func (e *Engine) setPreset(cmdDefault, writeDefault runtime.PermissionAction, rules []CommandRule) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	next := cloneEngineSnapshot(e.snap.Load())
	if cmdDefault != "" {
		next.defaultCommand = normalizeAction(cmdDefault, next.defaultCommand)
	}
	if writeDefault != "" {
		next.defaultWrite = normalizeAction(writeDefault, next.defaultWrite)
	}
	next.presetDeny = nil
	next.presetAsk = nil
	next.presetAllow = nil
	appendPresetRules(next, rules)
	e.snap.Store(next)
}

// EvalCategory returns the effective verdict for a CommandCategory (used for
// non-shell destructive tool gating without probing synthetic shell commands).
func (e *Engine) EvalCategory(cat agsh.CommandCategory) runtime.PermissionAction {
	if e == nil {
		return runtime.PermissionAsk
	}
	s := e.snap.Load()
	matchCat := func(rules []compiledRule) bool {
		for i := range rules {
			if rules[i].hasCategory && rules[i].category == cat && len(rules[i].prefix) == 0 && rules[i].match == nil {
				return true
			}
		}
		return false
	}
	switch {
	case matchCat(s.denyRules):
		return runtime.PermissionDeny
	case matchCat(s.askRules):
		return runtime.PermissionAsk
	case matchCat(s.allowRules):
		return runtime.PermissionAllow
	case matchCat(s.presetDeny):
		return runtime.PermissionDeny
	case matchCat(s.presetAsk):
		return runtime.PermissionAsk
	case matchCat(s.presetAllow):
		return runtime.PermissionAllow
	default:
		return s.defaultCommand
	}
}

// EvalCommand evaluates a resolved command argv against explicit rules
// (Deny > Ask > Allow), then mode preset rules (Deny > Ask > Allow), then Default.
func (e *Engine) EvalCommand(req agsh.CommandRequest) CommandDecision {
	if e == nil {
		return CommandDecision{Action: runtime.PermissionAsk, Reason: "no permission engine"}
	}
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return CommandDecision{Action: runtime.PermissionAllow}
	}

	s := e.snap.Load()
	cat, catReason := e.classifier.Classify(req.Argv)
	scope := agsh.CommandScope(req.Argv)

	if r, ok := matchCommandRules(s.denyRules, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: r.reason, Rule: r.name}
	}
	if r, ok := matchCommandRules(s.askRules, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchCommandRules(s.allowRules, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchCommandRules(s.presetDeny, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: r.reason, Rule: r.name}
	}
	if r, ok := matchCommandRules(s.presetAsk, req, cat); ok {
		return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchCommandRules(s.presetAllow, req, cat); ok {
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
		if s.defaultRead == runtime.PermissionAsk && e.pathGuard != nil && !e.pathGuard.IsWithinReadRoot(req) {
			return FileDecision{Action: runtime.PermissionAsk, Reason: "read outside workspace requires approval: " + req.Path}
		}
		if s.defaultRead == runtime.PermissionDeny && e.pathGuard != nil && !e.pathGuard.IsWithinReadRoot(req) {
			return FileDecision{Action: runtime.PermissionDeny, Reason: "read outside workspace denied: " + req.Path}
		}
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
