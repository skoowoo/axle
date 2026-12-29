package guard

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

// ReadPolicy controls whether reads outside Root + ReadableExtra + AllowRead
// are allowed by default (ReadAllow) or denied by default (ReadDeny).
type ReadPolicy uint8

const (
	// ReadAllow permits reads outside workspace root unless matched by Deny rules (default).
	ReadAllow ReadPolicy = iota
	// ReadDeny confines reads strictly to Root + ReadableExtra + AllowRead.
	ReadDeny
)

func (p ReadPolicy) String() string {
	switch p {
	case ReadDeny:
		return "deny"
	default:
		return "allow"
	}
}

// ParseReadPolicy parses "allow" or "deny" into a ReadPolicy.
func ParseReadPolicy(s string) (ReadPolicy, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "allow":
		return ReadAllow, true
	case "deny":
		return ReadDeny, true
	default:
		return ReadAllow, false
	}
}

func (p ReadPolicy) MarshalJSON() ([]byte, error) {
	return []byte(`"` + p.String() + `"`), nil
}

func (p *ReadPolicy) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	rp, ok := ParseReadPolicy(s)
	if !ok {
		return fmt.Errorf("invalid read policy %q (want allow or deny)", s)
	}
	*p = rp
	return nil
}

// BoundaryRule defines an explicit binary filesystem boundary rule (allow or deny).
//
// Precedence: explicit Deny > explicit Allow > workspace root boundary.
// A zero Op matches any operation (FileAny).
type BoundaryRule struct {
	// Name optionally identifies the rule in audit logs and RemoveRule.
	Name string
	// Deny selects whether matching blocks access (true) or explicitly permits it (false).
	Deny bool
	// Op selects which operations match: 0 / FileAny (read+write), FileReadAny (reads),
	// or FileWrite (writes).
	Op FileOp
	// Path is an absolute path, root-relative path (e.g. ".git/hooks"), "~/" home path,
	// or glob pattern (e.g. ".env*", "*.lock", "/tmp/build-*").
	Path string
	// Match optionally runs a custom predicate against the resolved FileRequest.
	Match func(FileRequest) bool
	// Reason is an optional human-readable explanation surfaced when blocked.
	Reason string
}

type compiledPathRule struct {
	name            string
	op              FileOp
	pattern         string
	resolvedPattern string
	isGlob          bool
	baseOnly        bool
	match           func(FileRequest) bool
	reason          string
}

// PathPattern describes an objective filesystem path matching rule (no allow/deny/ask semantics).
type PathPattern struct {
	Name   string
	Op     FileOp
	Path   string
	Match  func(FileRequest) bool
	Reason string
}

// PathMatch is returned when a PathMatcher matches a FileRequest.
type PathMatch struct {
	Name   string
	Reason string
}

// PathMatcher evaluates FileRequests against compiled glob/prefix/symlink-aware
// path patterns relative to a workspace root (lock-free reads, concurrent-safe mutations).
type PathMatcher struct {
	root string
	mu   sync.Mutex
	snap atomic.Pointer[[]compiledPathRule]
}

// NewPathMatcher constructs a PathMatcher anchored at root.
func NewPathMatcher(root string, patterns ...PathPattern) *PathMatcher {
	var cleanRoot string
	if root != "" {
		if abs, err := filepath.Abs(ExpandHome(root)); err == nil {
			cleanRoot = filepath.Clean(abs)
		}
	}
	m := &PathMatcher{root: cleanRoot}
	var init []compiledPathRule
	for _, p := range patterns {
		if cr, ok := compilePathRule(cleanRoot, p.Name, "match", p.Op, p.Path, p.Match, p.Reason); ok {
			init = append(init, cr)
		}
	}
	m.snap.Store(&init)
	return m
}

// Add appends one or more patterns to the matcher (concurrent-safe).
func (m *PathMatcher) Add(patterns ...PathPattern) {
	if m == nil || len(patterns) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	old := *m.snap.Load()
	next := make([]compiledPathRule, len(old), len(old)+len(patterns))
	copy(next, old)
	for _, p := range patterns {
		if cr, ok := compilePathRule(m.root, p.Name, "match", p.Op, p.Path, p.Match, p.Reason); ok {
			next = append(next, cr)
		}
	}
	m.snap.Store(&next)
}

// Remove deletes all patterns matching name (concurrent-safe).
func (m *PathMatcher) Remove(name string) bool {
	if m == nil || name == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	old := *m.snap.Load()
	next, removed := filterPathRules(old, name, false)
	if removed {
		m.snap.Store(&next)
	}
	return removed
}

// Match reports whether req matches any compiled pattern.
func (m *PathMatcher) Match(req FileRequest) (PathMatch, bool) {
	if m == nil {
		return PathMatch{}, false
	}
	rules := *m.snap.Load()
	if len(rules) == 0 {
		return PathMatch{}, false
	}
	cleaned, resolved := resolveRequestPaths(m.root, req)
	if r, ok := matchPathRules(rules, req, cleaned, resolved); ok {
		return PathMatch{Name: r.name, Reason: r.reason}, true
	}
	return PathMatch{}, false
}

type pathSnapshot struct {
	denyRules  []compiledPathRule
	allowRules []compiledPathRule
}

// PathGuard enforces hard workspace root containment and explicit read/write
// allow/deny boundaries. Reads are lock-free via copy-on-write snapshots;
// dynamic mutations are concurrent-safe.
type PathGuard struct {
	root           string     // cleaned absolute root (empty = no root restriction)
	resolvedRoot   string     // symlink-resolved root when available
	defaultRead    ReadPolicy // ReadAllow (default) or ReadDeny (outside root + ReadableExtra + AllowRead)
	allowDevNull   bool       // always allow /dev/null
	readableExtra  []string
	writableExtra  []string
	tempDirs       []string
	allowTempWrite atomic.Bool

	mu   sync.Mutex
	snap atomic.Pointer[pathSnapshot]
}

// PathGuardConfig configures a PathGuard.
// By default, PathGuard restricts writes to Root + WritableExtra (+ optional TempDirs)
// and permits non-denied reads (DefaultRead: ReadAllow); set DefaultRead: ReadDeny
// or add Rules, ReadableExtra, or DeniedPaths (e.g. DefaultSensitivePaths()) to
// tighten or expand boundaries.
type PathGuardConfig struct {
	Root           string
	DefaultRead    ReadPolicy
	ReadableExtra  []string
	WritableExtra  []string
	AllowTempWrite bool // when true, /tmp and os.TempDir() are writable (toggleable live via SetTempWriteAllowed)
	DeniedPaths    []string
	Rules          []BoundaryRule
}

// NewPathGuard constructs a PathGuard with pre-normalized prefixes and rules.
func NewPathGuard(cfg PathGuardConfig) *PathGuard {
	g := &PathGuard{
		defaultRead:  cfg.DefaultRead,
		allowDevNull: true,
	}
	if cfg.Root != "" {
		if abs, err := filepath.Abs(ExpandHome(cfg.Root)); err == nil {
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
	if g.root != "" {
		rawTmp := []string{"/tmp"}
		if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
			rawTmp = append(rawTmp, tmp)
		}
		g.tempDirs = normalizePathPrefixes(g.root, rawTmp)
	}
	g.allowTempWrite.Store(cfg.AllowTempWrite)

	s := &pathSnapshot{}
	for _, p := range cfg.DeniedPaths {
		if cr, ok := g.compilePathRule(BoundaryRule{Deny: true, Op: FileAny, Path: p}); ok {
			s.denyRules = append(s.denyRules, cr)
		}
	}
	g.appendPathRules(s, cfg.Rules)
	g.snap.Store(s)
	return g
}

// SetTempWriteAllowed dynamically toggles whether temp directories (/tmp, os.TempDir)
// are treated as writable workspace extras (used when switching between read-only and writable).
func (g *PathGuard) SetTempWriteAllowed(allow bool) {
	if g == nil {
		return
	}
	g.allowTempWrite.Store(allow)
}

// TempWriteAllowed reports whether temp directories are currently treated as writable extras.
func (g *PathGuard) TempWriteAllowed() bool {
	if g == nil {
		return false
	}
	return g.allowTempWrite.Load()
}

// IsAllowedTempPath reports whether absPath lies inside an allowed temp directory
// (/tmp or os.TempDir()) while AllowTempWrite is currently enabled.
func (g *PathGuard) IsAllowedTempPath(absPath string) bool {
	if g == nil || !g.allowTempWrite.Load() || len(g.tempDirs) == 0 {
		return false
	}
	cleaned := filepath.Clean(absPath)
	resolved := resolvePathForWrite(cleaned)
	for _, tmp := range g.tempDirs {
		if isWithin(cleaned, tmp) || isWithin(resolved, tmp) {
			return true
		}
	}
	return false
}

func normalizePathPrefixes(root string, paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = ExpandHome(strings.TrimSpace(p))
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

func (g *PathGuard) compilePathRule(r BoundaryRule) (compiledPathRule, bool) {
	verb := "allow"
	if r.Deny {
		verb = "deny"
	}
	return compilePathRule(g.root, r.Name, verb, r.Op, r.Path, r.Match, r.Reason)
}

func compilePathRule(root, name, defaultVerb string, op FileOp, path string, match func(FileRequest) bool, reason string) (compiledPathRule, bool) {
	rawPath := strings.TrimSpace(path)
	if rawPath == "" && match == nil {
		return compiledPathRule{}, false
	}
	if op == 0 {
		op = FileAny
	}
	cr := compiledPathRule{
		name:   name,
		op:     op,
		match:  match,
		reason: reason,
	}
	if rawPath != "" {
		expanded := ExpandHome(rawPath)
		cr.isGlob = strings.IndexAny(expanded, "*?[") >= 0
		if cr.isGlob && strings.IndexByte(expanded, '/') < 0 {
			cr.baseOnly = true
			cr.pattern = expanded
		} else {
			if !filepath.IsAbs(expanded) && root != "" {
				expanded = filepath.Join(root, expanded)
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
			cr.name = defaultVerb + ":" + op.String() + ":" + rawPath
		} else {
			cr.name = defaultVerb + ":" + op.String() + ":custom"
		}
	}
	if cr.reason == "" {
		cr.reason = "matched path rule " + cr.name
	}
	return cr, true
}

func (g *PathGuard) appendPathRules(s *pathSnapshot, rules []BoundaryRule) {
	for _, r := range rules {
		cr, ok := g.compilePathRule(r)
		if !ok {
			continue
		}
		if r.Deny {
			s.denyRules = append(s.denyRules, cr)
		} else {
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
	if len(old.allowRules) > 0 {
		cp.allowRules = make([]compiledPathRule, len(old.allowRules))
		copy(cp.allowRules, old.allowRules)
	}
	return cp
}

// AddRule appends one or more explicit BoundaryRules at runtime (concurrent-safe).
func (g *PathGuard) AddRule(rules ...BoundaryRule) *PathGuard {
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

// RemoveRule removes all BoundaryRules with the given Name (concurrent-safe).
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
	return g.addPathOpRules(false, FileReadAny, paths)
}

// AllowWrite adds explicit write allowlist paths at runtime.
func (g *PathGuard) AllowWrite(paths ...string) *PathGuard {
	return g.addPathOpRules(false, FileWrite, paths)
}

// DenyRead adds explicit read denylist paths at runtime.
func (g *PathGuard) DenyRead(paths ...string) *PathGuard {
	return g.addPathOpRules(true, FileReadAny, paths)
}

// DenyWrite adds explicit write denylist paths at runtime.
func (g *PathGuard) DenyWrite(paths ...string) *PathGuard {
	return g.addPathOpRules(true, FileWrite, paths)
}

// DenyPath adds explicit read+write denylist paths at runtime.
func (g *PathGuard) DenyPath(paths ...string) *PathGuard {
	return g.addPathOpRules(true, FileAny, paths)
}

func (g *PathGuard) addPathOpRules(deny bool, op FileOp, paths []string) *PathGuard {
	if g == nil || len(paths) == 0 {
		return g
	}
	rules := make([]BoundaryRule, 0, len(paths))
	for _, p := range paths {
		rules = append(rules, BoundaryRule{Deny: deny, Op: op, Path: p})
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

// DefaultRead returns the fallback read policy outside Root + ReadableExtra + AllowRead.
func (g *PathGuard) DefaultRead() ReadPolicy {
	if g == nil {
		return ReadAllow
	}
	return g.defaultRead
}

// IsWithinReadRoot reports whether req lies inside Root, ReadableExtra,
// WritableExtra, or an allowed temp directory.
func (g *PathGuard) IsWithinReadRoot(req FileRequest) bool {
	if g == nil || g.root == "" {
		return true
	}
	cleaned, resolved := resolveRequestPaths(g.root, req)
	return g.isWithinReadPaths(cleaned, resolved)
}

func (g *PathGuard) isWithinReadPaths(cleaned, resolved string) bool {
	if isWithin(cleaned, g.root) || isWithin(cleaned, g.resolvedRoot) ||
		isWithin(resolved, g.root) || isWithin(resolved, g.resolvedRoot) {
		return true
	}
	for _, extra := range g.readableExtra {
		if isWithin(cleaned, extra) || isWithin(resolved, extra) {
			return true
		}
	}
	for _, extra := range g.writableExtra {
		if isWithin(cleaned, extra) || isWithin(resolved, extra) {
			return true
		}
	}
	if g.allowTempWrite.Load() {
		for _, tmp := range g.tempDirs {
			if isWithin(cleaned, tmp) || isWithin(resolved, tmp) {
				return true
			}
		}
	}
	return false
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

// PathCheck is the binary boundary verdict returned by PathGuard.Check.
type PathCheck struct {
	Allowed  bool
	Explicit bool   // true when an explicit rule or workspace boundary denial matched
	Rule     string // matched rule name or "path_guard"
	Reason   string
}

func resolveRequestPaths(root string, req FileRequest) (cleaned, resolved string) {
	rawPath := ExpandHome(req.Path)
	if !filepath.IsAbs(rawPath) {
		base := ExpandHome(strings.TrimSpace(req.Cwd))
		if base == "" {
			base = root
		} else if !filepath.IsAbs(base) {
			if root != "" {
				base = filepath.Join(root, base)
			} else if abs, err := filepath.Abs(base); err == nil {
				base = abs
			}
		}
		if base != "" {
			rawPath = filepath.Join(base, rawPath)
		}
	}
	cleaned = filepath.Clean(rawPath)
	resolved = cleaned
	if req.Op == FileWrite {
		resolved = resolvePathForWrite(cleaned)
	} else if r, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(r)
	}
	return cleaned, resolved
}

// Check evaluates a filesystem access against explicit BoundaryRules (Deny > Allow)
// and workspace root bounds.
func (g *PathGuard) Check(req FileRequest) PathCheck {
	if g == nil {
		return PathCheck{Allowed: true}
	}
	cleaned, resolved := resolveRequestPaths(g.root, req)
	if g.allowDevNull && cleaned == "/dev/null" {
		return PathCheck{Allowed: true, Explicit: true, Reason: "access to /dev/null"}
	}

	s := g.snap.Load()
	if r, ok := matchPathRules(s.denyRules, req, cleaned, resolved); ok {
		return PathCheck{Allowed: false, Explicit: true, Rule: r.name, Reason: r.reason}
	}
	if r, ok := matchPathRules(s.allowRules, req, cleaned, resolved); ok {
		return PathCheck{Allowed: true, Explicit: true, Rule: r.name, Reason: r.reason}
	}

	if g.root == "" {
		return PathCheck{Allowed: true}
	}

	if req.Op == FileWrite {
		if isWithin(resolved, g.root) || isWithin(resolved, g.resolvedRoot) {
			return PathCheck{Allowed: true}
		}
		for _, extra := range g.writableExtra {
			if isWithin(resolved, extra) {
				return PathCheck{Allowed: true}
			}
		}
		if g.allowTempWrite.Load() {
			for _, tmp := range g.tempDirs {
				if isWithin(resolved, tmp) {
					return PathCheck{Allowed: true}
				}
			}
		}
		return PathCheck{
			Allowed:  false,
			Explicit: true,
			Rule:     "path_guard",
			Reason:   "write outside workspace root denied: " + cleaned,
		}
	}

	// Read / ReadDir / Stat.
	if g.defaultRead == ReadDeny {
		if g.isWithinReadPaths(cleaned, resolved) {
			return PathCheck{Allowed: true}
		}
		return PathCheck{
			Allowed:  false,
			Explicit: true,
			Rule:     "path_guard",
			Reason:   "read outside workspace root denied: " + cleaned,
		}
	}

	return PathCheck{Allowed: true}
}

// CheckDirChange reports whether cd into absDir is permitted under the workspace root
// and explicit read rules.
func (g *PathGuard) CheckDirChange(absDir string) (bool, string) {
	if g == nil {
		return true, ""
	}
	cleaned := filepath.Clean(absDir)
	resolved := cleaned
	if r, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(r)
	}
	s := g.snap.Load()
	req := FileRequest{Path: cleaned, Op: FileReadDir}
	if r, ok := matchPathRules(s.denyRules, req, cleaned, resolved); ok {
		return false, r.reason
	}
	if g.root == "" {
		return true, ""
	}
	if isWithin(cleaned, g.root) || isWithin(resolved, g.resolvedRoot) {
		return true, ""
	}
	for _, extra := range g.writableExtra {
		if isWithin(cleaned, extra) || isWithin(resolved, extra) {
			return true, ""
		}
	}
	if g.allowTempWrite.Load() {
		for _, tmp := range g.tempDirs {
			if isWithin(cleaned, tmp) || isWithin(resolved, tmp) {
				return true, ""
			}
		}
	}
	for _, extra := range g.readableExtra {
		if isWithin(cleaned, extra) || isWithin(resolved, extra) {
			return true, ""
		}
	}
	if _, ok := matchPathRules(s.allowRules, req, cleaned, resolved); ok {
		return true, ""
	}
	return false, "cd outside workspace root denied: " + cleaned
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

// ExpandHome expands a leading "~" or "~/" path prefix against the user's home directory.
func ExpandHome(p string) string {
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
