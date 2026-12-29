package agsh

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileConfig is the declarative JSON runtime/sandbox configuration schema used
// by the standalone agsh CLI. agsh.New never reads config files automatically.
type FileConfig struct {
	Cwd      string            `json:"cwd,omitempty"`
	Timeout  string            `json:"timeout,omitempty"`
	ReadOnly bool              `json:"read_only,omitempty"`
	Path     PathFileConfig    `json:"path,omitempty"`
	Env      EnvFileConfig     `json:"env,omitempty"`
	Sandbox  SandboxFileConfig `json:"sandbox,omitempty"`
	Output   OutputFileConfig  `json:"output,omitempty"`
	AuditLog string            `json:"audit_log,omitempty"`
}

type PathFileConfig struct {
	Root               string   `json:"root,omitempty"`
	DefaultRead        string   `json:"default_read,omitempty"` // "allow" (default) | "deny" (outside root + allow_read)
	AllowRead          []string `json:"allow_read,omitempty"`
	AllowWrite         []string `json:"allow_write,omitempty"`
	DenyRead           []string `json:"deny_read,omitempty"`
	DenyWrite          []string `json:"deny_write,omitempty"`
	DenySensitivePaths bool     `json:"deny_sensitive_paths,omitempty"`
}

type EnvFileConfig struct {
	NonInteractive bool              `json:"non_interactive,omitempty"`
	DenySensitive  bool              `json:"deny_sensitive,omitempty"`
	Allow          []string          `json:"allow,omitempty"`
	Deny           []string          `json:"deny,omitempty"`
	Set            map[string]string `json:"set,omitempty"`
}

type SandboxFileConfig struct {
	Backend        string `json:"backend,omitempty"`
	Network        string `json:"network,omitempty"`
	DenyTempWrite  bool   `json:"deny_temp_write,omitempty"`
	DenyCacheWrite bool   `json:"deny_cache_write,omitempty"`
}

type OutputFileConfig struct {
	MaxBytes      int    `json:"max_bytes,omitempty"`
	MaxLines      int    `json:"max_lines,omitempty"`
	ArtifactDir   string `json:"artifact_dir,omitempty"`
	MaxSpillBytes int64  `json:"max_spill_bytes,omitempty"`
	Sanitize      bool   `json:"sanitize,omitempty"`
	DisableMarker bool   `json:"disable_marker,omitempty"`
}

// ParseConfig strictly decodes JSON config bytes into a FileConfig.
func ParseConfig(data []byte) (FileConfig, error) {
	var cfg FileConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return FileConfig{}, fmt.Errorf("parse agsh config: %w", err)
	}
	return cfg, nil
}

// LoadConfigFile explicitly reads and parses a JSON config file from path.
func LoadConfigFile(path string) (FileConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return FileConfig{}, fmt.Errorf("read agsh config %q: %w", path, err)
	}
	cfg, err := ParseConfig(raw)
	if err != nil {
		return FileConfig{}, fmt.Errorf("parse agsh config %q: %w", path, err)
	}
	return cfg, nil
}

// ResolveDir resolves the effective working directory from cwdOverride,
// FileConfig.Cwd, or os.Getwd().
func (fc FileConfig) ResolveDir(cwdOverride string) (string, error) {
	dir := strings.TrimSpace(cwdOverride)
	if dir == "" {
		dir = strings.TrimSpace(fc.Cwd)
	}
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve cwd: %w", err)
		}
	}
	dir = ExpandHome(dir)
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("abs cwd %q: %w", dir, err)
	}
	return filepath.Clean(abs), nil
}

// BuildPathGuard compiles PathFileConfig into a *PathGuard anchored at dir.
func (fc FileConfig) BuildPathGuard(dir string, readOnly bool) *PathGuard {
	root := strings.TrimSpace(fc.Path.Root)
	if root == "" {
		root = dir
	} else {
		root = ExpandHome(root)
		if !filepath.IsAbs(root) && dir != "" {
			root = filepath.Join(dir, root)
		}
	}

	var pathRules []BoundaryRule
	add := func(deny bool, op FileOp, list []string) {
		for _, p := range list {
			pathRules = append(pathRules, BoundaryRule{Deny: deny, Op: op, Path: p})
		}
	}
	if fc.Path.DenySensitivePaths {
		add(true, FileAny, DefaultSensitivePaths())
	}
	add(true, FileReadAny, fc.Path.DenyRead)
	add(true, FileWrite, fc.Path.DenyWrite)
	add(false, FileReadAny, fc.Path.AllowRead)
	add(false, FileWrite, fc.Path.AllowWrite)

	defaultRead, _ := ParseReadPolicy(fc.Path.DefaultRead)
	if root == "" && len(pathRules) == 0 && defaultRead == ReadAllow {
		return nil
	}
	return NewPathGuard(PathGuardConfig{
		Root:           root,
		DefaultRead:    defaultRead,
		AllowTempWrite: !readOnly && !fc.Sandbox.DenyTempWrite,
		Rules:          pathRules,
	})
}

// BuildConfig compiles FileConfig into a runtime Config ready for agsh.New.
func (fc FileConfig) BuildConfig(cwdOverride string, readOnlyOverride bool) (Config, error) {
	return fc.BuildConfigWithPathGuard(cwdOverride, readOnlyOverride, nil)
}

// BuildConfigWithPathGuard compiles FileConfig into a runtime Config using pg
// when non-nil (avoiding redundant PathGuard compilation when the host already
// built one via BuildPathGuard).
func (fc FileConfig) BuildConfigWithPathGuard(cwdOverride string, readOnlyOverride bool, pg *PathGuard) (Config, error) {
	dir, err := fc.ResolveDir(cwdOverride)
	if err != nil {
		return Config{}, err
	}
	if s := strings.TrimSpace(fc.Path.DefaultRead); s != "" {
		if _, ok := ParseReadPolicy(s); !ok {
			return Config{}, fmt.Errorf("invalid path.default_read %q (want allow or deny)", s)
		}
	}
	readOnly := fc.ReadOnly || readOnlyOverride

	var timeout time.Duration
	if s := strings.TrimSpace(fc.Timeout); s != "" {
		d, perr := time.ParseDuration(s)
		if perr != nil {
			return Config{}, fmt.Errorf("invalid timeout %q: %w", s, perr)
		}
		timeout = d
	}

	var sb Sandbox
	if name := strings.TrimSpace(fc.Sandbox.Backend); name != "" {
		resolved, rerr := ResolveSandbox(name)
		if rerr != nil {
			return Config{}, rerr
		}
		sb = resolved
	}

	netMode := NetworkAll
	if s := strings.TrimSpace(fc.Sandbox.Network); s != "" {
		nm, ok := ParseNetworkMode(s)
		if !ok {
			return Config{}, fmt.Errorf("invalid sandbox.network %q (want all, localhost, or none)", s)
		}
		netMode = nm
	} else if readOnly {
		netMode = NetworkNone
	}

	var aud AuditSink
	if p := strings.TrimSpace(fc.AuditLog); p != "" {
		s, oerr := OpenAuditFile(ExpandHome(p))
		if oerr != nil {
			return Config{}, fmt.Errorf("open audit_log %q: %w", p, oerr)
		}
		aud = s
	}

	var artDir string
	if p := strings.TrimSpace(fc.Output.ArtifactDir); p != "" {
		artDir = ExpandHome(p)
		if !filepath.IsAbs(artDir) {
			artDir = filepath.Join(dir, artDir)
		}
	}

	if pg == nil {
		pg = fc.BuildPathGuard(dir, readOnly)
	}
	if artDir != "" && pg != nil {
		pg.AllowRead(artDir)
	}

	return Config{
		Dir:       dir,
		PathGuard: pg,
		ReadOnly:  readOnly,
		Env: EnvConfig{
			Set:            fc.Env.Set,
			NonInteractive: fc.Env.NonInteractive,
			DenySensitive:  fc.Env.DenySensitive,
			Allow:          fc.Env.Allow,
			Deny:           fc.Env.Deny,
		},
		Sandbox: SandboxConfig{
			Backend:        sb,
			Network:        netMode,
			DenyTempWrite:  fc.Sandbox.DenyTempWrite,
			DenyCacheWrite: fc.Sandbox.DenyCacheWrite,
		},
		Audit: aud,
		Output: OutputConfig{
			MaxBytes:      fc.Output.MaxBytes,
			MaxLines:      fc.Output.MaxLines,
			ArtifactDir:   artDir,
			MaxSpillBytes: fc.Output.MaxSpillBytes,
			Sanitize:      fc.Output.Sanitize,
			DisableMarker: fc.Output.DisableMarker,
		},
		Timeout: timeout,
	}, nil
}
