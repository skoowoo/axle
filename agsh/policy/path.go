package policy

import (
	"os"
	"path/filepath"
	"strings"
)

// PathGuard enforces workspace root containment and sensitive path protection.
// All fields are immutable after construction for lock-free concurrent reads.
type PathGuard struct {
	root            string // cleaned absolute root (empty = no root restriction)
	resolvedRoot    string // symlink-resolved root when available
	restrictReads   bool   // if true, reads outside root are denied
	allowDevNull    bool   // always allow /dev/null
	deniedPrefixes  []string
	writableExtra   []string // additional writable prefixes (e.g. TMPDIR)
}

// PathGuardConfig configures a PathGuard.
type PathGuardConfig struct {
	Root          string
	RestrictReads bool
	WritableExtra []string
	DeniedPaths   []string
}

// NewPathGuard constructs a PathGuard with pre-normalized prefixes.
func NewPathGuard(cfg PathGuardConfig) *PathGuard {
	g := &PathGuard{
		restrictReads: cfg.RestrictReads,
		allowDevNull:  true,
	}
	if cfg.Root != "" {
		abs, err := filepath.Abs(cfg.Root)
		if err == nil {
			g.root = filepath.Clean(abs)
			if resolved, rerr := filepath.EvalSymlinks(g.root); rerr == nil {
				g.resolvedRoot = filepath.Clean(resolved)
			} else {
				g.resolvedRoot = g.root
			}
		}
	}

	for _, p := range cfg.WritableExtra {
		if abs, err := filepath.Abs(p); err == nil {
			cleaned := filepath.Clean(abs)
			g.writableExtra = append(g.writableExtra, cleaned)
			if resolved, rerr := filepath.EvalSymlinks(cleaned); rerr == nil && resolved != cleaned {
				g.writableExtra = append(g.writableExtra, filepath.Clean(resolved))
			}
		}
	}

	// Default sensitive paths (credentials, keys, system configs).
	defaults := defaultSensitivePaths()
	g.deniedPrefixes = make([]string, 0, len(defaults)+len(cfg.DeniedPaths))
	g.deniedPrefixes = append(g.deniedPrefixes, defaults...)
	for _, p := range cfg.DeniedPaths {
		if abs, err := filepath.Abs(p); err == nil {
			g.deniedPrefixes = append(g.deniedPrefixes, filepath.Clean(abs))
		}
	}
	return g
}

// Root returns the normalized workspace root (or "" if unconstrained).
func (g *PathGuard) Root() string {
	if g == nil {
		return ""
	}
	return g.root
}

// RestrictReads reports whether reads outside Root are blocked.
func (g *PathGuard) RestrictReads() bool {
	if g == nil {
		return false
	}
	return g.restrictReads
}

// WritableExtra returns additional normalized writable directory prefixes.
func (g *PathGuard) WritableExtra() []string {
	if g == nil || len(g.writableExtra) == 0 {
		return nil
	}
	out := make([]string, len(g.writableExtra))
	copy(out, g.writableExtra)
	return out
}

// Check evaluates a filesystem access against workspace bounds and sensitive paths.
// Returns (Allow, "") if permitted, or (Deny, reason) if blocked.
func (g *PathGuard) Check(absPath string, op FileOp) (Action, string) {
	if g == nil {
		return Allow, ""
	}
	cleaned := filepath.Clean(absPath)
	if g.allowDevNull && cleaned == "/dev/null" {
		return Allow, ""
	}

	// Check sensitive paths first (blocks both read and write to credential dirs).
	for _, prefix := range g.deniedPrefixes {
		if isWithin(cleaned, prefix) {
			return Deny, "access to sensitive path denied: " + cleaned
		}
	}

	if g.root == "" {
		return Allow, ""
	}

	// For writes, always resolve existing parent symlinks to prevent symlink escapes.
	target := cleaned
	if op == FileWrite {
		target = resolvePathForWrite(cleaned)
		for _, prefix := range g.deniedPrefixes {
			if isWithin(target, prefix) {
				return Deny, "symlink resolves to sensitive path: " + target
			}
		}
		if isWithin(target, g.root) || isWithin(target, g.resolvedRoot) {
			return Allow, ""
		}
		for _, extra := range g.writableExtra {
			if isWithin(target, extra) {
				return Allow, ""
			}
		}
		return Deny, "write outside workspace root denied: " + cleaned
	}

	// Read / ReadDir / Stat.
	if g.restrictReads {
		if isWithin(cleaned, g.root) || isWithin(cleaned, g.resolvedRoot) {
			return Allow, ""
		}
		for _, extra := range g.writableExtra {
			if isWithin(cleaned, extra) {
				return Allow, ""
			}
		}
		return Deny, "read outside workspace root denied: " + cleaned
	}
	return Allow, ""
}

// CheckDirChange checks whether cd into absDir is permitted under the workspace root.
func (g *PathGuard) CheckDirChange(absDir string) (Action, string) {
	if g == nil || g.root == "" {
		return Allow, ""
	}
	cleaned := filepath.Clean(absDir)
	resolved := cleaned
	if r, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(r)
	}
	if isWithin(cleaned, g.root) || isWithin(resolved, g.resolvedRoot) {
		return Allow, ""
	}
	return Deny, "cd outside workspace root denied: " + cleaned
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

func defaultSensitivePaths() []string {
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
	}
	out := make([]string, 0, len(rels))
	for _, r := range rels {
		out = append(out, filepath.Clean(filepath.Join(home, r)))
	}
	return out
}
