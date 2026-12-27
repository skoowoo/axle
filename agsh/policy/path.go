package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

// PathRule defines an explicit filesystem access rule, symmetric with command Rule.
//
// Precedence: explicit Deny > explicit Ask > explicit Allow > workspace boundary + Mode baseline.
// A zero Op matches any operation (FileAny).
type PathRule struct {
	// Name optionally identifies the rule in Decision.Rule, audit logs, and RemovePathRule.
	Name string
	// Action is the verdict applied when matched (Allow, Ask, or Deny).
	Action Action
	// Op selects which operations match: 0 / FileAny (read+write), FileReadAny (reads),
	// or FileWrite (writes).
	Op FileOp
	// Path is an absolute path, root-relative path (e.g. ".git/hooks"), "~/" home path,
	// or glob pattern (e.g. ".env*", "*.lock", "/tmp/build-*").
	Path string
	// Match optionally runs a custom predicate against the resolved FileRequest.
	Match func(FileRequest) bool
	// Reason is an optional human-readable explanation surfaced in Decision.Reason.
	Reason string
}

type compiledPathRule struct {
	name            string
	action          Action
	op              FileOp
	pattern         string
	resolvedPattern string
	isGlob          bool
	baseOnly        bool
	match           func(FileRequest) bool
	reason          string
}

type pathSnapshot struct {
	denyRules  []compiledPathRule
	askRules   []compiledPathRule
	allowRules []compiledPathRule
}

// PathGuard enforces workspace root containment and explicit read/write allow,
// ask, and deny rules. Reads are lock-free via copy-on-write snapshots; dynamic
// mutations (AllowRead/AllowWrite/DenyRead/DenyWrite/AddRule/RemoveRule) are
// concurrent-safe.
type PathGuard struct {
	root          string // cleaned absolute root (empty = no root restriction)
	resolvedRoot  string // symlink-resolved root when available
	restrictReads bool   // if true, reads outside root + ReadableExtra + AllowRead are denied
	allowDevNull  bool   // always allow /dev/null
	readableExtra []string
	writableExtra []string

	mu   sync.Mutex
	snap atomic.Pointer[pathSnapshot]
}

// PathGuardConfig configures a PathGuard.
// By default, PathGuard only restricts writes to Root + WritableExtra;
// add Rules, RestrictReads, ReadableExtra, or DeniedPaths (e.g. DefaultSensitivePaths())
// to tighten or expand access.
type PathGuardConfig struct {
	Root          string
	RestrictReads bool
	ReadableExtra []string
	WritableExtra []string
	DeniedPaths   []string
	Rules         []PathRule
}

// NewPathGuard constructs a PathGuard with pre-normalized prefixes and rules.
func NewPathGuard(cfg PathGuardConfig) *PathGuard {
	g := &PathGuard{
		restrictReads: cfg.RestrictReads,
		allowDevNull:  true,
	}
	if cfg.Root != "" {
		if abs, err := filepath.Abs(expandHome(cfg.Root)); err == nil {
			g.root = filepath.Clean(abs)
			if resolved, rerr := filepath.EvalSymlinks(g.root); rerr == nil {
				g.resolvedRoot = filepath.Clean(resolved)
			} else {
				g.resolvedRoot = g.root
			}
		}
	}

	g.readableExtra = normalizePathPrefixes(g.root, cfg.ReadableExtra)
	g.writableExtra = normalizePathPrefixes(g.root, cfg.WritableExtra)

	s := &pathSnapshot{}
	for _, p := range cfg.DeniedPaths {
		if cr, ok := g.compilePathRule(PathRule{Action: Deny, Op: FileAny, Path: p}); ok {
			s.denyRules = append(s.denyRules, cr)
		}
	}
	g.appendPathRules(s, cfg.Rules)
	g.snap.Store(s)
	return g
}

func normalizePathPrefixes(root string, paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = expandHome(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) && root != "" {
			p = filepath.Join(root, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		cleaned := filepath.Clean(abs)
		out = append(out, cleaned)
		if resolved, rerr := filepath.EvalSymlinks(cleaned); rerr == nil && resolved != cleaned {
			out = append(out, filepath.Clean(resolved))
		}
	}
	return out
}

func (g *PathGuard) compilePathRule(r PathRule) (compiledPathRule, bool) {
	rawPath := strings.TrimSpace(r.Path)
	if rawPath == "" && r.Match == nil {
		return compiledPathRule{}, false
	}

	op := r.Op
	if op == 0 {
		op = FileAny
	}

	cr := compiledPathRule{
		name:   r.Name,
		action: r.Action,
		op:     op,
		match:  r.Match,
		reason: r.Reason,
	}

	if rawPath != "" {
		expanded := expandHome(rawPath)
		cr.isGlob = strings.IndexAny(expanded, "*?[") >= 0
		if cr.isGlob && strings.IndexByte(expanded, '/') < 0 {
			cr.baseOnly = true
			cr.pattern = expanded
		} else {
			if !filepath.IsAbs(expanded) && g.root != "" {
				expanded = filepath.Join(g.root, expanded)
			}
			if !cr.isGlob {
				if abs, err := filepath.Abs(expanded); err == nil {
					expanded = filepath.Clean(abs)
				}
				cr.pattern = expanded
				if resolved := resolvePathForWrite(expanded); resolved != expanded {
					cr.resolvedPattern = resolved
				}
			} else {
				if !filepath.IsAbs(expanded) {
					if abs, err := filepath.Abs(expanded); err == nil {
						expanded = abs
					}
				}
				cr.pattern = filepath.Clean(expanded)
			}
		}
	}

	if cr.name == "" {
		if rawPath != "" {
			cr.name = r.Action.String() + ":" + op.String() + ":" + rawPath
		} else {
			cr.name = r.Action.String() + ":" + op.String() + ":custom"
		}
	}
	if cr.reason == "" {
		cr.reason = "matched path rule " + cr.name
	}
	return cr, true
}

func (g *PathGuard) appendPathRules(s *pathSnapshot, rules []PathRule) {
	for _, r := range rules {
		cr, ok := g.compilePathRule(r)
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

func clonePathSnapshot(old *pathSnapshot) *pathSnapshot {
	cp := &pathSnapshot{}
	if len(old.denyRules) > 0 {
		cp.denyRules = make([]compiledPathRule, len(old.denyRules))
		copy(cp.denyRules, old.denyRules)
	}
	if len(old.askRules) > 0 {
		cp.askRules = make([]compiledPathRule, len(old.askRules))
		copy(cp.askRules, old.askRules)
	}
	if len(old.allowRules) > 0 {
		cp.allowRules = make([]compiledPathRule, len(old.allowRules))
		copy(cp.allowRules, old.allowRules)
	}
	return cp
}

// AddRule appends one or more explicit PathRules at runtime (concurrent-safe).
func (g *PathGuard) AddRule(rules ...PathRule) *PathGuard {
	if g == nil || len(rules) == 0 {
		return g
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	next := clonePathSnapshot(g.snap.Load())
	g.appendPathRules(next, rules)
	g.snap.Store(next)
	return g
}

// RemoveRule removes all PathRules with the given Name (concurrent-safe).
func (g *PathGuard) RemoveRule(name string) bool {
	if g == nil || name == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	old := g.snap.Load()
	next := &pathSnapshot{}
	var removed bool
	next.denyRules, removed = filterPathRules(old.denyRules, name, removed)
	next.askRules, removed = filterPathRules(old.askRules, name, removed)
	next.allowRules, removed = filterPathRules(old.allowRules, name, removed)
	if removed {
		g.snap.Store(next)
	}
	return removed
}

func filterPathRules(rules []compiledPathRule, name string, removed bool) ([]compiledPathRule, bool) {
	if len(rules) == 0 {
		return nil, removed
	}
	out := make([]compiledPathRule, 0, len(rules))
	for _, r := range rules {
		if r.name == name {
			removed = true
			continue
		}
		out = append(out, r)
	}
	return out, removed
}

// AllowRead adds explicit read allowlist paths at runtime.
func (g *PathGuard) AllowRead(paths ...string) *PathGuard {
	return g.addPathOpRules(Allow, FileReadAny, paths)
}

// AllowWrite adds explicit write allowlist paths at runtime.
func (g *PathGuard) AllowWrite(paths ...string) *PathGuard {
	return g.addPathOpRules(Allow, FileWrite, paths)
}

// DenyRead adds explicit read denylist paths at runtime.
func (g *PathGuard) DenyRead(paths ...string) *PathGuard {
	return g.addPathOpRules(Deny, FileReadAny, paths)
}

// DenyWrite adds explicit write denylist paths at runtime.
func (g *PathGuard) DenyWrite(paths ...string) *PathGuard {
	return g.addPathOpRules(Deny, FileWrite, paths)
}

// DenyPath adds explicit read+write denylist paths at runtime.
func (g *PathGuard) DenyPath(paths ...string) *PathGuard {
	return g.addPathOpRules(Deny, FileAny, paths)
}

// AskRead adds explicit read approval paths at runtime.
func (g *PathGuard) AskRead(paths ...string) *PathGuard {
	return g.addPathOpRules(Ask, FileReadAny, paths)
}

// AskWrite adds explicit write approval paths at runtime.
func (g *PathGuard) AskWrite(paths ...string) *PathGuard {
	return g.addPathOpRules(Ask, FileWrite, paths)
}

func (g *PathGuard) addPathOpRules(action Action, op FileOp, paths []string) *PathGuard {
	if g == nil || len(paths) == 0 {
		return g
	}
	rules := make([]PathRule, 0, len(paths))
	for _, p := range paths {
		rules = append(rules, PathRule{Action: action, Op: op, Path: p})
	}
	return g.AddRule(rules...)
}

// Root returns the normalized workspace root (or "" if unconstrained).
func (g *PathGuard) Root() string {
	if g == nil {
		return ""
	}
	return g.root
}

// RestrictReads reports whether reads outside Root + ReadablePaths are blocked.
func (g *PathGuard) RestrictReads() bool {
	if g == nil {
		return false
	}
	return g.restrictReads
}

// ReadablePaths returns concrete readable paths (ReadableExtra + explicit AllowRead rules)
// for synchronization with OS sandboxes.
func (g *PathGuard) ReadablePaths() []string {
	if g == nil {
		return nil
	}
	s := g.snap.Load()
	return collectConcreteRulePaths(g.readableExtra, s.allowRules, FileReadAny)
}

// WritablePaths returns concrete writable paths (WritableExtra + explicit AllowWrite rules)
// for synchronization with OS sandboxes.
func (g *PathGuard) WritablePaths() []string {
	if g == nil {
		return nil
	}
	s := g.snap.Load()
	return collectConcreteRulePaths(g.writableExtra, s.allowRules, FileWrite)
}

// WritableExtra returns additional normalized writable directory prefixes (alias for WritablePaths).
func (g *PathGuard) WritableExtra() []string {
	return g.WritablePaths()
}

// DeniedReadPaths returns concrete read-denied paths for synchronization with OS sandboxes.
func (g *PathGuard) DeniedReadPaths() []string {
	if g == nil {
		return nil
	}
	s := g.snap.Load()
	return collectConcreteRulePaths(nil, s.denyRules, FileReadAny)
}

// DeniedWritePaths returns concrete write-denied paths for synchronization with OS sandboxes.
func (g *PathGuard) DeniedWritePaths() []string {
	if g == nil {
		return nil
	}
	s := g.snap.Load()
	return collectConcreteRulePaths(nil, s.denyRules, FileWrite)
}

// DeniedPaths returns all concrete denied paths (read or write).
func (g *PathGuard) DeniedPaths() []string {
	if g == nil {
		return nil
	}
	s := g.snap.Load()
	return collectConcreteRulePaths(nil, s.denyRules, FileAny)
}

func collectConcreteRulePaths(base []string, rules []compiledPathRule, op FileOp) []string {
	var out []string
	seen := make(map[string]struct{}, len(base)+len(rules))
	add := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range base {
		add(p)
	}
	for i := range rules {
		r := &rules[i]
		if r.isGlob || r.pattern == "" || r.match != nil {
			continue
		}
		if r.op.Matches(op) {
			add(r.pattern)
		}
	}
	return out
}

// Eval evaluates a filesystem access against explicit PathRules (Deny > Ask > Allow)
// and workspace root bounds. explicit is true when an explicit rule or boundary
// denial produced the decision (skipping Mode baseline fallback).
func (g *PathGuard) Eval(req FileRequest) (Decision, bool) {
	if g == nil {
		return Decision{Action: Allow}, false
	}
	rawPath := expandHome(req.Path)
	if !filepath.IsAbs(rawPath) {
		base := expandHome(strings.TrimSpace(req.Cwd))
		if base == "" {
			base = g.root
		} else if !filepath.IsAbs(base) {
			if g.root != "" {
				base = filepath.Join(g.root, base)
			} else if abs, err := filepath.Abs(base); err == nil {
				base = abs
			}
		}
		if base != "" {
			rawPath = filepath.Join(base, rawPath)
		}
	}
	cleaned := filepath.Clean(rawPath)
	if g.allowDevNull && cleaned == "/dev/null" {
		return Decision{Action: Allow, Reason: "access to /dev/null"}, true
	}

	resolved := cleaned
	if req.Op == FileWrite {
		resolved = resolvePathForWrite(cleaned)
	} else if r, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(r)
	}

	s := g.snap.Load()
	if r, ok := matchPathRules(s.denyRules, req, cleaned, resolved); ok {
		return Decision{Action: Deny, Reason: r.reason, Rule: r.name}, true
	}
	if r, ok := matchPathRules(s.askRules, req, cleaned, resolved); ok {
		return Decision{Action: Ask, Reason: r.reason, Rule: r.name}, true
	}
	if r, ok := matchPathRules(s.allowRules, req, cleaned, resolved); ok {
		return Decision{Action: Allow, Reason: r.reason, Rule: r.name}, true
	}

	if g.root == "" {
		return Decision{Action: Allow}, false
	}

	if req.Op == FileWrite {
		if isWithin(resolved, g.root) || isWithin(resolved, g.resolvedRoot) {
			return Decision{Action: Allow}, false
		}
		for _, extra := range g.writableExtra {
			if isWithin(resolved, extra) {
				return Decision{Action: Allow}, false
			}
		}
		return Decision{Action: Deny, Reason: "write outside workspace root denied: " + cleaned, Rule: "path_guard"}, true
	}

	// Read / ReadDir / Stat.
	if g.restrictReads {
		if isWithin(cleaned, g.root) || isWithin(cleaned, g.resolvedRoot) ||
			isWithin(resolved, g.root) || isWithin(resolved, g.resolvedRoot) {
			return Decision{Action: Allow}, false
		}
		for _, extra := range g.readableExtra {
			if isWithin(cleaned, extra) || isWithin(resolved, extra) {
				return Decision{Action: Allow}, false
			}
		}
		for _, extra := range g.writableExtra {
			if isWithin(cleaned, extra) || isWithin(resolved, extra) {
				return Decision{Action: Allow}, false
			}
		}
		return Decision{Action: Deny, Reason: "read outside workspace root denied: " + cleaned, Rule: "path_guard"}, true
	}

	return Decision{Action: Allow}, false
}

// Check evaluates a filesystem access against workspace bounds and explicit rules.
// Relative paths are resolved against the PathGuard root when configured.
// Returns (Allow, "") if permitted, or (Deny/Ask, reason) if constrained.
func (g *PathGuard) Check(path string, op FileOp) (Action, string) {
	dec, _ := g.Eval(FileRequest{Path: path, Op: op})
	if dec.Action == Allow {
		return Allow, ""
	}
	return dec.Action, dec.Reason
}

// CheckDirChange checks whether cd into absDir is permitted under the workspace root
// and explicit read rules.
func (g *PathGuard) CheckDirChange(absDir string) (Action, string) {
	if g == nil {
		return Allow, ""
	}
	cleaned := filepath.Clean(absDir)
	resolved := cleaned
	if r, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(r)
	}
	s := g.snap.Load()
	req := FileRequest{Path: cleaned, Op: FileReadDir}
	if r, ok := matchPathRules(s.denyRules, req, cleaned, resolved); ok {
		return Deny, r.reason
	}
	if g.root == "" {
		return Allow, ""
	}
	if isWithin(cleaned, g.root) || isWithin(resolved, g.resolvedRoot) {
		return Allow, ""
	}
	for _, extra := range g.writableExtra {
		if isWithin(cleaned, extra) || isWithin(resolved, extra) {
			return Allow, ""
		}
	}
	for _, extra := range g.readableExtra {
		if isWithin(cleaned, extra) || isWithin(resolved, extra) {
			return Allow, ""
		}
	}
	if _, ok := matchPathRules(s.allowRules, req, cleaned, resolved); ok {
		return Allow, ""
	}
	return Deny, "cd outside workspace root denied: " + cleaned
}

func matchPathRules(rules []compiledPathRule, req FileRequest, cleaned, resolved string) (compiledPathRule, bool) {
	for i := range rules {
		r := &rules[i]
		if !r.op.Matches(req.Op) {
			continue
		}
		if r.pattern != "" {
			if !matchCompiledPath(r, cleaned, resolved) {
				continue
			}
		}
		if r.match != nil && !r.match(req) {
			continue
		}
		return *r, true
	}
	return compiledPathRule{}, false
}

func matchCompiledPath(r *compiledPathRule, cleaned, resolved string) bool {
	if r.isGlob {
		if r.baseOnly {
			if ok, _ := filepath.Match(r.pattern, filepath.Base(cleaned)); ok {
				return true
			}
			if resolved != cleaned {
				if ok, _ := filepath.Match(r.pattern, filepath.Base(resolved)); ok {
					return true
				}
			}
			return false
		}
		if ok, _ := filepath.Match(r.pattern, cleaned); ok {
			return true
		}
		if resolved != cleaned {
			if ok, _ := filepath.Match(r.pattern, resolved); ok {
				return true
			}
		}
		return false
	}

	if isWithin(cleaned, r.pattern) || isWithin(resolved, r.pattern) {
		return true
	}
	if r.resolvedPattern != "" && (isWithin(cleaned, r.resolvedPattern) || isWithin(resolved, r.resolvedPattern)) {
		return true
	}
	return false
}

// isWithin returns true if p == base or p is inside directory base.
// Zero allocations.
func isWithin(p, base string) bool {
	if base == "" {
		return false
	}
	if p == base {
		return true
	}
	if base == string(filepath.Separator) {
		return strings.HasPrefix(p, base)
	}
	return len(p) > len(base) && strings.HasPrefix(p, base) && p[len(base)] == filepath.Separator
}

// resolvePathForWrite resolves symlinks on the longest existing ancestor of p.
func resolvePathForWrite(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r)
	}
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	for dir != "/" && dir != "." && dir != "" {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Clean(filepath.Join(r, base))
		}
		base = filepath.Join(filepath.Base(dir), base)
		dir = filepath.Dir(dir)
	}
	return p
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// DefaultSensitivePaths returns a preset list of common credential/key paths
// that hosts can pass to PathGuardConfig.DeniedPaths or DenyRead/DenyPath
// when stricter isolation is desired.
func DefaultSensitivePaths() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	rels := []string{
		".ssh",
		".gnupg",
		".aws",
		".kube",
		".netrc",
		".npmrc",
		".pypirc",
		".docker/config.json",
		".config/gh",
		".config/gcloud",
	}
	if runtime.GOOS == "darwin" {
		rels = append(rels, "Library/Keychains")
	}
	out := make([]string, 0, len(rels))
	for _, r := range rels {
		out = append(out, filepath.Clean(filepath.Join(home, r)))
	}
	return out
}
