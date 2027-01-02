package permission

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

// --- Engine ---

// EngineConfig configures a unified permission Engine.
type EngineConfig struct {
	Cwd            string
	Mode           Mode // defaults to ModeStandard when empty
	CommandRules   []CommandRule
	PathGuard      *agsh.PathGuard
	Classifier     *agsh.Classifier
	PreflightShell bool // statically evaluate bash before execution (custom Exec / no agsh hooks)
	IsolateWrites  bool // keeps PathGuard temp writes disabled across live mode changes
	Checkers       []runtime.PermissionChecker
}

// Engine is Axle's single lock-free, concurrent-safe permission engine governing
// file tools, shell commands/redirections, and MCP/custom Go tools uniformly.
type Engine struct {
	cwd            string
	classifier     *agsh.Classifier
	pathGuard      *agsh.PathGuard
	isolateWrites  bool
	preflightShell atomic.Bool

	mu   sync.Mutex
	snap atomic.Pointer[engineSnapshot]
}

var _ runtime.PermissionChecker = (*Engine)(nil)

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

	mode := ModeStandard
	if parsed, ok := ParseMode(string(cfg.Mode)); ok {
		mode = parsed
	}

	e := &Engine{
		cwd:           absCwd,
		classifier:    cls,
		pathGuard:     cfg.PathGuard,
		isolateWrites: cfg.IsolateWrites,
	}
	e.preflightShell.Store(cfg.PreflightShell)
	s := &engineSnapshot{
		mode:     mode,
		checkers: copyNonNilCheckers(cfg.Checkers),
	}
	appendCompiledRules(s, cfg.CommandRules)
	e.snap.Store(s)
	return e
}

// --- Evaluation ---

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

// EvalCommand evaluates a resolved command argv in deterministic precedence order:
//  1. Immutable hard red lines (sudo, dd, catastrophic rm)
//  2. Explicit user specific rules (Deny > Ask > Allow)
//  3. Explicit user category rules (Deny > Ask > Allow)
//  4. Active Mode baseline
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

	// 1. Immutable hard red lines always deny.
	if r, ok := matchCommandRules(immutableHardDenyRules, req, cat, false); ok {
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: r.reason, Rule: r.name}
	}

	// 2. Explicit specific rules (prefix / custom predicate) beat category rules.
	if r, ok := matchCommandRules(s.denyRules, req, cat, false); ok {
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: r.reason, Rule: r.name}
	}
	if r, ok := matchCommandRules(s.askRules, req, cat, false); ok {
		return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchCommandRules(s.allowRules, req, cat, false); ok {
		return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}

	// 3. Explicit category-only rules.
	if r, ok := matchCommandRules(s.denyRules, req, cat, true); ok {
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: r.reason, Rule: r.name}
	}
	if r, ok := matchCommandRules(s.askRules, req, cat, true); ok {
		return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}
	if r, ok := matchCommandRules(s.allowRules, req, cat, true); ok {
		return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
	}

	// 4. Active Mode baseline.
	switch s.mode {
	case ModeReadOnly:
		if cat == agsh.CategoryReadOnly {
			return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: catReason, Rule: "preset:allow:category:readonly", Scope: scope}
		}
		return CommandDecision{Action: runtime.PermissionDeny, Category: cat, Reason: "blocked by permission rules: " + catReason}
	case ModeSupervised:
		if cat == agsh.CategoryReadOnly {
			return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: catReason, Rule: "preset:allow:category:readonly", Scope: scope}
		}
		return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: catReason, Scope: scope}
	case ModePermissive:
		return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: "default allow", Scope: scope}
	default: // ModeStandard
		if r, ok := matchAllCommandRules(standardPresetAskRules, req, cat); ok {
			return CommandDecision{Action: runtime.PermissionAsk, Category: cat, Reason: r.reason, Rule: r.name, Scope: scope}
		}
		return CommandDecision{Action: runtime.PermissionAllow, Category: cat, Reason: "default allow", Scope: scope}
	}
}

// EvalFile evaluates a filesystem access against PathGuard (the single source of
// truth for hard read/write boundaries) and the active Mode write gate.
func (e *Engine) EvalFile(req agsh.FileRequest) FileDecision {
	if e == nil {
		return FileDecision{Action: runtime.PermissionAsk, Reason: "no permission engine"}
	}
	if req.Path == "/dev/null" {
		return FileDecision{Action: runtime.PermissionAllow, Reason: "access to /dev/null"}
	}

	if e.pathGuard != nil {
		chk := e.pathGuard.Check(req)
		if !chk.Allowed {
			reason := chk.Reason
			if reason == "" {
				reason = "denied by path policy"
			}
			return FileDecision{Action: runtime.PermissionDeny, Reason: reason, Rule: chk.Rule}
		}
	}

	if req.Op != agsh.FileWrite {
		return FileDecision{Action: runtime.PermissionAllow, Reason: "read file access"}
	}

	switch e.DefaultWrite() {
	case runtime.PermissionAllow:
		return FileDecision{Action: runtime.PermissionAllow, Reason: "workspace write allowed"}
	case runtime.PermissionDeny:
		return FileDecision{Action: runtime.PermissionDeny, Reason: "read-only policy blocks file write: " + req.Path}
	default:
		return FileDecision{Action: runtime.PermissionAsk, Reason: "file write requires approval: " + req.Path}
	}
}

// --- Rules & Live Mutation ---

// CommandRule defines an explicit command permission rule (Allow / Ask / Deny).
// Precedence: immutable hard red lines > explicit user rules (specific before
// category; Deny > Ask > Allow) > active Mode baseline.
type CommandRule struct {
	Name     string
	Action   runtime.PermissionAction
	Prefix   string
	Category agsh.CommandCategory
	Match    func(agsh.CommandRequest) bool
	Reason   string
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
	if e.pathGuard != nil {
		e.pathGuard.SetTempWriteAllowed(parsed != ModeReadOnly && !e.isolateWrites)
	}
	return nil
}

// SetCheckers atomically installs Go/MCP tool checkers evaluated ahead of Mode and path rules.
func (e *Engine) SetCheckers(checkers []runtime.PermissionChecker) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	next := cloneEngineSnapshot(e.snap.Load())
	next.checkers = copyNonNilCheckers(checkers)
	e.snap.Store(next)
}

// EnableShellPreflight makes Evaluate statically inspect bash before execution.
// Used when a custom Exec replaces agsh and no post-expansion hooks will run.
func (e *Engine) EnableShellPreflight() {
	if e != nil {
		e.preflightShell.Store(true)
	}
}

// AllowWorkspaceWrites enables autonomous workspace writes for the active
// session (used when a user approves writes for the session in ModeSupervised;
// no-op in ModeReadOnly).
func (e *Engine) AllowWorkspaceWrites() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.snap.Load()
	if cur.mode == ModeReadOnly || cur.sessionAllowWrite {
		return
	}
	next := cloneEngineSnapshot(cur)
	next.sessionAllowWrite = true
	e.snap.Store(next)
}

// AddCommandRule appends explicit command permission rules (concurrent-safe).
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

// AllowCommand adds explicit Allow command prefix rules (e.g. "go test").
func (e *Engine) AllowCommand(prefixes ...string) *Engine {
	return e.addPrefixRules(runtime.PermissionAllow, prefixes)
}

// AskCommand adds explicit Ask command prefix rules.
func (e *Engine) AskCommand(prefixes ...string) *Engine {
	return e.addPrefixRules(runtime.PermissionAsk, prefixes)
}

// DenyCommand adds explicit Deny command prefix rules.
func (e *Engine) DenyCommand(prefixes ...string) *Engine {
	return e.addPrefixRules(runtime.PermissionDeny, prefixes)
}

// --- Accessors ---

// Mode returns the Engine's active permission mode.
func (e *Engine) Mode() Mode {
	if e == nil {
		return ModeStandard
	}
	return e.snap.Load().mode
}

// IsReadOnly reports whether this Engine denies writes.
func (e *Engine) IsReadOnly() bool {
	return e.Mode() == ModeReadOnly
}

// DefaultCommand returns the active Mode's fallback verdict for unmatched commands.
func (e *Engine) DefaultCommand() runtime.PermissionAction {
	if e == nil {
		return runtime.PermissionAsk
	}
	return defaultCommandForMode(e.snap.Load().mode)
}

// DefaultWrite returns the active verdict for writes inside allowed workspace bounds.
func (e *Engine) DefaultWrite() runtime.PermissionAction {
	if e == nil {
		return runtime.PermissionAsk
	}
	s := e.snap.Load()
	switch s.mode {
	case ModeReadOnly:
		return runtime.PermissionDeny
	case ModeSupervised:
		if s.sessionAllowWrite {
			return runtime.PermissionAllow
		}
		return runtime.PermissionAsk
	default:
		return runtime.PermissionAllow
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

// --- Internal Snapshot Types & Helpers ---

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

func (r compiledRule) isCategoryOnly() bool {
	return r.hasCategory && len(r.prefix) == 0 && r.match == nil
}

type engineSnapshot struct {
	mode              Mode
	sessionAllowWrite bool
	checkers          []runtime.PermissionChecker
	// Explicit user/session rules (preserved intact across ApplyMode transitions).
	denyRules  []compiledRule
	askRules   []compiledRule
	allowRules []compiledRule
}

func copyNonNilCheckers(checkers []runtime.PermissionChecker) []runtime.PermissionChecker {
	var out []runtime.PermissionChecker
	for _, checker := range checkers {
		if checker != nil {
			out = append(out, checker)
		}
	}
	return out
}

func defaultCommandForMode(mode Mode) runtime.PermissionAction {
	switch mode {
	case ModeReadOnly:
		return runtime.PermissionDeny
	case ModeSupervised:
		return runtime.PermissionAsk
	default:
		return runtime.PermissionAllow
	}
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
