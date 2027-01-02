package permission

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

var configFileMu sync.Mutex

// Rules is Axle's declarative JSON permission rules (.axle/permissions.json or
// ~/.config/axle/permissions.json).
//
// It expresses security as a Mode baseline ("readonly" | "supervised" |
// "standard" | "permissive", defaulting to "standard") plus explicit delta rules
// for OS sandbox posture, filesystem boundaries, shell commands, and child env
// filtering. Immutable hard red lines (privilege escalation, catastrophic rm,
// sensitive host paths/env, .git/hooks, .git/config, .axle/permissions.json,
// .axle/policy.json, and ~/.config/axle) are always enforced automatically.
type Rules struct {
	Mode    Mode         `json:"mode,omitempty"`
	Sandbox SandboxRules `json:"sandbox,omitempty"`
	Path    PathRules    `json:"path,omitempty"`
	Command CommandRules `json:"command,omitempty"`
	Env     EnvRules     `json:"env,omitempty"`
}

// SandboxRules configures OS-level child-process isolation.
type SandboxRules struct {
	Backend       string `json:"backend,omitempty"`        // "auto" (default) | "strict" | "seatbelt" | "landlock" | "off"
	Network       string `json:"network,omitempty"`        // "all" (default; "none" in readonly) | "none"
	IsolateWrites bool   `json:"isolate_writes,omitempty"` // confine writes strictly to workspace + allow_write (no /tmp or host caches)
}

// PathRules configures hard filesystem boundaries enforced identically
// across LocalFS (read/edit/write), agsh shell I/O (redirections/cd), and OS sandboxes.
type PathRules struct {
	DefaultRead string   `json:"default_read,omitempty"` // "allow" (default) | "deny" (outside workspace + allow_read)
	AllowRead   []string `json:"allow_read,omitempty"`
	AllowWrite  []string `json:"allow_write,omitempty"`
	DenyRead    []string `json:"deny_read,omitempty"`
	DenyWrite   []string `json:"deny_write,omitempty"`
}

// CommandRules declares explicit command prefix overrides layered on top
// of the active Mode preset (immutable hard red lines always win).
type CommandRules struct {
	Allow []string `json:"allow,omitempty"`
	Ask   []string `json:"ask,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// EnvRules declares child-process environment variable overrides on top
// of Axle's built-in sensitive-variable ingress scrubbing.
type EnvRules struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// EffectiveMode parses and returns fc.Mode, defaulting to ModeStandard when unset.
func (fc Rules) EffectiveMode() (Mode, error) {
	if strings.TrimSpace(string(fc.Mode)) == "" {
		return ModeStandard, nil
	}
	m, ok := ParseMode(string(fc.Mode))
	if !ok {
		return "", fmt.Errorf("invalid mode %q (want readonly|supervised|standard|permissive)", fc.Mode)
	}
	return m, nil
}

// BuildEngine compiles Rules into a live *Engine anchored at dir.
func (fc Rules) BuildEngine(dir string) (*Engine, error) {
	return fc.BuildEngineWithDirs(dir, nil, nil)
}

// BuildEngineWithDirs compiles Rules into a live *Engine anchored at dir
// with additional read-only and writable workspace directories.
func (fc Rules) BuildEngineWithDirs(dir string, extraReadable, extraWritable []string) (*Engine, error) {
	mode, err := fc.EffectiveMode()
	if err != nil {
		return nil, err
	}
	defaultRead, ok := agsh.ParseReadAccess(fc.Path.DefaultRead)
	if !ok {
		return nil, fmt.Errorf("invalid path.default_read %q (want allow or deny)", fc.Path.DefaultRead)
	}

	readOnly := mode == ModeReadOnly
	pg := fc.buildPathGuard(dir, defaultRead, readOnly, extraReadable, extraWritable)

	var userRules []CommandRule
	for _, p := range fc.Command.Deny {
		userRules = append(userRules, CommandRule{Action: runtime.PermissionDeny, Prefix: p})
	}
	for _, p := range fc.Command.Ask {
		userRules = append(userRules, CommandRule{Action: runtime.PermissionAsk, Prefix: p})
	}
	for _, p := range fc.Command.Allow {
		userRules = append(userRules, CommandRule{Action: runtime.PermissionAllow, Prefix: p})
	}

	return NewEngine(EngineConfig{
		Cwd:           dir,
		Mode:          mode,
		CommandRules:  userRules,
		PathGuard:     pg,
		IsolateWrites: fc.Sandbox.IsolateWrites,
	}), nil
}

// BuildShellConfig compiles Rules' Sandbox and Env posture into an agsh.Config
// bound to dir and eng.
func (fc Rules) BuildShellConfig(dir string, eng *Engine) (agsh.Config, error) {
	readOnly := false
	if eng != nil {
		readOnly = eng.IsReadOnly()
	} else {
		mode, err := fc.EffectiveMode()
		if err != nil {
			return agsh.Config{}, err
		}
		readOnly = mode == ModeReadOnly
	}
	backendName := strings.TrimSpace(fc.Sandbox.Backend)
	if backendName == "" {
		backendName = "auto"
	}
	sb, err := agsh.ResolveSandbox(backendName)
	if err != nil {
		return agsh.Config{}, err
	}

	netMode := agsh.NetworkAll
	if rawNet := strings.TrimSpace(fc.Sandbox.Network); rawNet != "" {
		nm, ok := agsh.ParseNetworkMode(rawNet)
		if !ok {
			return agsh.Config{}, fmt.Errorf("invalid sandbox.network %q (want all or none)", rawNet)
		}
		netMode = nm
	}
	if readOnly {
		netMode = agsh.NetworkNone
	}
	if strings.EqualFold(backendName, "strict") && netMode == agsh.NetworkNone && !sb.Capabilities().NetworkLimit {
		return agsh.Config{}, fmt.Errorf("strict sandbox with network=none requires kernel network isolation (%s)", sb.Capabilities().Detail)
	}

	cfg := agsh.Config{
		Dir:      dir,
		ReadOnly: readOnly,
		Env: agsh.EnvConfig{
			NonInteractive: true,
			DenySensitive:  true,
			Allow:          fc.Env.Allow,
			Deny:           fc.Env.Deny,
		},
		Sandbox: agsh.SandboxConfig{
			Backend:       sb,
			Network:       netMode,
			IsolateWrites: fc.Sandbox.IsolateWrites,
		},
	}
	if eng != nil {
		cfg.PathGuard = eng.PathGuard()
		cfg.Classifier = eng.Classifier()
	}
	return cfg, nil
}

// ParseRules strictly decodes JSON bytes into a Rules (rejecting unknown fields).
func ParseRules(data []byte) (Rules, error) {
	var cfg Rules
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Rules{}, fmt.Errorf("parse permission rules: %w", err)
	}
	return cfg, nil
}

// LoadRulesFile explicitly reads and parses a JSON rules file from path.
func LoadRulesFile(path string) (Rules, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Rules{}, fmt.Errorf("read permission rules %q: %w", path, err)
	}
	cfg, err := ParseRules(raw)
	if err != nil {
		return Rules{}, fmt.Errorf("parse permission rules %q: %w", path, err)
	}
	return cfg, nil
}

// MutateRulesFile loads path (or starts from a zero Rules if missing),
// applies fn, and atomically writes the formatted JSON back to path.
func MutateRulesFile(path string, fn func(*Rules)) error {
	configFileMu.Lock()
	defer configFileMu.Unlock()

	var cfg Rules
	raw, err := os.ReadFile(path)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		cfg, err = ParseRules(raw)
		if err != nil {
			return fmt.Errorf("parse permission rules %q: %w", path, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read permission rules %q: %w", path, err)
	}

	if fn != nil {
		fn(&cfg)
	}

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode permission rules: %w", err)
	}
	out = append(out, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".axle-rules-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// --- Internal PathGuard Compilation ---

func (fc Rules) buildPathGuard(dir string, defaultRead agsh.ReadAccess, readOnly bool, extraReadable, extraWritable []string) *agsh.PathGuard {
	var rules []agsh.BoundaryRule
	for _, p := range hardDenyReadPaths {
		rules = append(rules, agsh.BoundaryRule{
			Name:   "deny:read:" + p,
			Deny:   true,
			Op:     agsh.FileRead,
			Path:   p,
			Reason: "reading " + p + " is denied",
		})
	}
	for _, p := range hardDenyWritePaths {
		rules = append(rules, agsh.BoundaryRule{
			Name:   "deny:write:" + p,
			Deny:   true,
			Op:     agsh.FileWrite,
			Path:   p,
			Reason: "writing to " + p + " is denied",
		})
	}

	// External ReadOnlyDirs (e.g. skill directories outside the workspace, including
	// under os.TempDir()) must remain strictly non-writable across both LocalFS and OS sandboxes.
	writableRoots := make([]string, 0, 1+len(extraWritable)+len(fc.Path.AllowWrite))
	if dir != "" {
		writableRoots = append(writableRoots, normalizeBoundaryPath(dir, dir))
	}
	for _, w := range extraWritable {
		if norm := normalizeBoundaryPath(dir, w); norm != "" {
			writableRoots = append(writableRoots, norm)
		}
	}
	for _, w := range fc.Path.AllowWrite {
		if norm := normalizeBoundaryPath(dir, w); norm != "" {
			writableRoots = append(writableRoots, norm)
		}
	}
	for _, ro := range extraReadable {
		normRO := normalizeBoundaryPath(dir, ro)
		if normRO == "" || isWithinAnyRoot(normRO, writableRoots) {
			continue
		}
		rules = append(rules, agsh.BoundaryRule{
			Name:   "deny:write:readonly-dir:" + normRO,
			Deny:   true,
			Op:     agsh.FileWrite,
			Path:   normRO,
			Reason: "path is in a read-only directory: " + normRO,
		})
	}

	allowRead := append(append([]string(nil), extraReadable...), fc.Path.AllowRead...)
	allowWrite := append(append([]string(nil), extraWritable...), fc.Path.AllowWrite...)

	return agsh.NewPathGuard(agsh.PathGuardConfig{
		Root:           dir,
		DefaultRead:    defaultRead,
		AllowRead:      allowRead,
		AllowWrite:     allowWrite,
		DenyRead:       fc.Path.DenyRead,
		DenyWrite:      fc.Path.DenyWrite,
		DeniedPaths:    agsh.DefaultSensitivePaths(),
		AllowTempWrite: !readOnly && !fc.Sandbox.IsolateWrites,
		Rules:          rules,
	})
}

func normalizeBoundaryPath(base, raw string) string {
	p := agsh.ExpandHome(strings.TrimSpace(raw))
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && base != "" {
		p = filepath.Join(base, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = filepath.Clean(abs)
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}

func isWithinAnyRoot(target string, roots []string) bool {
	for _, root := range roots {
		if root == "" {
			continue
		}
		rel, err := filepath.Rel(root, target)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
