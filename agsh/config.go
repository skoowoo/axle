package agsh

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agsh/policy"
)

// FileConfig is the unified JSON configuration schema shared by the agsh CLI
// (~/.config/agsh/config.json / --config) and Go SDK hosts.
type FileConfig struct {
	Mode     string            `json:"mode"`
	Cwd      string            `json:"cwd"`
	Timeout  string            `json:"timeout"`
	Command  CommandFileConfig `json:"command"`
	Path     PathFileConfig    `json:"path"`
	Env      EnvFileConfig     `json:"env"`
	Sandbox  SandboxFileConfig `json:"sandbox"`
	Output   OutputFileConfig  `json:"output"`
	AuditLog string            `json:"audit_log"`
}

type CommandFileConfig struct {
	Allow              []string          `json:"allow"`
	Deny               []string          `json:"deny"`
	Ask                []string          `json:"ask"`
	AllowCategories    []string          `json:"allow_categories"`
	DenyCategories     []string          `json:"deny_categories"`
	AskCategories      []string          `json:"ask_categories"`
	Classify           map[string]string `json:"classify"`
	DenyCatastrophicRM bool              `json:"deny_catastrophic_rm"`
}

type PathFileConfig struct {
	Root               string   `json:"root"`
	RestrictReads      bool     `json:"restrict_reads"`
	AllowRead          []string `json:"allow_read"`
	AllowWrite         []string `json:"allow_write"`
	DenyRead           []string `json:"deny_read"`
	DenyWrite          []string `json:"deny_write"`
	AskRead            []string `json:"ask_read"`
	AskWrite           []string `json:"ask_write"`
	DenySensitivePaths bool     `json:"deny_sensitive_paths"`
}

type EnvFileConfig struct {
	NonInteractive bool              `json:"non_interactive"`
	DenySensitive  bool              `json:"deny_sensitive"`
	Allow          []string          `json:"allow"`
	Deny           []string          `json:"deny"`
	Set            map[string]string `json:"set"`
}

type SandboxFileConfig struct {
	Backend        string `json:"backend"`
	Network        string `json:"network"`
	DenyTempWrite  bool   `json:"deny_temp_write"`
	DenyCacheWrite bool   `json:"deny_cache_write"`
}

type OutputFileConfig struct {
	MaxBytes      int    `json:"max_bytes"`
	MaxLines      int    `json:"max_lines"`
	ArtifactDir   string `json:"artifact_dir"`
	MaxSpillBytes int64  `json:"max_spill_bytes"`
	Sanitize      bool   `json:"sanitize"`
	DisableMarker bool   `json:"disable_marker"`
}

// DefaultConfigPath returns ~/.config/agsh/config.json (or "" if the home dir cannot be resolved).
func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "agsh", "config.json")
}

// ParseConfig strictly decodes JSON config bytes into a FileConfig (rejecting unknown fields).
func ParseConfig(data []byte) (FileConfig, error) {
	var cfg FileConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return FileConfig{}, fmt.Errorf("parse agsh config: %w", err)
	}
	return cfg, nil
}

// LoadConfigFile reads and parses a JSON config file from path.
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

var configFileMu sync.Mutex

// MutateConfigFile loads path (or initializes a default config if missing), applies fn,
// and atomically writes the formatted JSON back to path.
func MutateConfigFile(path string, fn func(cfg *FileConfig)) error {
	configFileMu.Lock()
	defer configFileMu.Unlock()

	var cfg FileConfig
	raw, err := os.ReadFile(path)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		cfg, err = ParseConfig(raw)
		if err != nil {
			return fmt.Errorf("parse agsh config %q: %w", path, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read agsh config %q: %w", path, err)
	}

	fn(&cfg)

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal agsh config: %w", err)
	}
	out = append(out, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".agsh-*.json.tmp")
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

// ResolveDir resolves the effective working directory, preferring cwdOverride
// over fc.Cwd and falling back to os.Getwd().
func (fc FileConfig) ResolveDir(cwdOverride string) (string, error) {
	dir := strings.TrimSpace(cwdOverride)
	if dir == "" {
		dir = strings.TrimSpace(fc.Cwd)
	}
	if dir == "" {
		return os.Getwd()
	}
	return filepath.Abs(dir)
}

// BuildPolicy compiles the command and path sections of fc into a *DefaultEngine.
// modeOverride, if non-empty, overrides fc.Mode.
func (fc FileConfig) BuildPolicy(dir, modeOverride string) (*DefaultEngine, error) {
	modeStr := fc.Mode
	if modeOverride != "" {
		modeStr = modeOverride
	}
	if modeStr == "" {
		modeStr = "ask"
	}
	mode, ok := policy.ParseMode(modeStr)
	if !ok {
		return nil, fmt.Errorf("invalid mode %q (want readonly|safe|allowlist|bypass)", modeStr)
	}

	root := strings.TrimSpace(fc.Path.Root)
	switch root {
	case "":
		root = dir
	case "-":
		root = ""
	default:
		if !filepath.IsAbs(root) && dir != "" {
			root = filepath.Join(dir, root)
		}
	}

	var pathRules []PathRule
	addPathRules := func(action Action, op FileOp, list []string) {
		for _, p := range list {
			pathRules = append(pathRules, PathRule{Action: action, Op: op, Path: p})
		}
	}
	if fc.Path.DenySensitivePaths {
		addPathRules(Deny, FileAny, DefaultSensitivePaths())
	}
	addPathRules(Deny, FileReadAny, fc.Path.DenyRead)
	addPathRules(Deny, FileWrite, fc.Path.DenyWrite)
	addPathRules(Ask, FileReadAny, fc.Path.AskRead)
	addPathRules(Ask, FileWrite, fc.Path.AskWrite)
	addPathRules(Allow, FileReadAny, fc.Path.AllowRead)
	addPathRules(Allow, FileWrite, fc.Path.AllowWrite)

	var writableExtra []string
	if root != "" && !fc.Sandbox.DenyTempWrite && mode != policy.ModeReadOnly {
		writableExtra = append(writableExtra, "/tmp")
		if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
			writableExtra = append(writableExtra, tmp)
		}
	}

	var pg *PathGuard
	if root != "" || len(pathRules) > 0 || fc.Path.RestrictReads || len(writableExtra) > 0 {
		pg = NewPathGuard(PathGuardConfig{
			Root:          root,
			RestrictReads: fc.Path.RestrictReads,
			WritableExtra: writableExtra,
			Rules:         pathRules,
		})
	}

	var cls *Classifier
	if len(fc.Command.Classify) > 0 {
		cls = DefaultClassifier().Clone()
		for cmd, catStr := range fc.Command.Classify {
			cat, ok := parseFileCategory(catStr)
			if !ok {
				return nil, fmt.Errorf("invalid classify category %q for %q", catStr, cmd)
			}
			cls.Set(cmd, cat)
		}
	}

	var rules []Rule
	if fc.Command.DenyCatastrophicRM {
		rules = append(rules, Rule{
			Name:   "deny:catastrophic-rm",
			Action: Deny,
			Match: func(req CommandRequest) bool {
				return policy.IsCatastrophicRM(req.Argv)
			},
			Reason: "catastrophic recursive rm target denied",
		})
	}
	for _, p := range fc.Command.Deny {
		rules = append(rules, Rule{Action: Deny, Prefix: p})
	}
	for _, p := range fc.Command.Ask {
		rules = append(rules, Rule{Action: Ask, Prefix: p})
	}
	for _, p := range fc.Command.Allow {
		rules = append(rules, Rule{Action: Allow, Prefix: p})
	}
	addCatRules := func(action Action, list []string) error {
		for _, s := range list {
			cat, ok := parseFileCategory(s)
			if !ok {
				return fmt.Errorf("invalid %s category %q", action.String(), s)
			}
			rules = append(rules, Rule{Action: action, Category: cat})
		}
		return nil
	}
	if err := addCatRules(Deny, fc.Command.DenyCategories); err != nil {
		return nil, err
	}
	if err := addCatRules(Ask, fc.Command.AskCategories); err != nil {
		return nil, err
	}
	if err := addCatRules(Allow, fc.Command.AllowCategories); err != nil {
		return nil, err
	}

	return NewEngine(PolicyConfig{
		Mode:       mode,
		Rules:      rules,
		Classifier: cls,
		PathGuard:  pg,
	}), nil
}

// BuildConfig compiles fc into a ready-to-use runtime Config and *DefaultEngine.
// Callers may attach Approver, Builtins, StreamStdout/Stderr, or mutate the returned
// engine before calling agsh.New(cfg). If fc.AuditLog is set, the returned Config.Audit
// is opened and closed when Shell.Close() is called.
func (fc FileConfig) BuildConfig(cwdOverride, modeOverride string) (Config, *DefaultEngine, error) {
	dir, err := fc.ResolveDir(cwdOverride)
	if err != nil {
		return Config{}, nil, err
	}
	eng, err := fc.BuildPolicy(dir, modeOverride)
	if err != nil {
		return Config{}, nil, err
	}

	var timeout time.Duration
	if ts := strings.TrimSpace(fc.Timeout); ts != "" {
		timeout, err = time.ParseDuration(ts)
		if err != nil {
			return Config{}, nil, fmt.Errorf("invalid timeout %q: %w", ts, err)
		}
	}

	sbName := strings.TrimSpace(fc.Sandbox.Backend)
	if sbName == "" {
		sbName = "auto"
	}
	sb, err := ResolveSandbox(sbName)
	if err != nil {
		return Config{}, nil, err
	}

	netMode := NetworkAll
	if ns := strings.TrimSpace(fc.Sandbox.Network); ns != "" {
		nm, ok := ParseNetworkMode(ns)
		if !ok {
			return Config{}, nil, fmt.Errorf("invalid sandbox.network %q (want all|localhost|none)", ns)
		}
		netMode = nm
	}

	var sink AuditSink
	if ap := strings.TrimSpace(fc.AuditLog); ap != "" {
		s, err := OpenAuditFile(ap)
		if err != nil {
			return Config{}, nil, fmt.Errorf("open audit log %q: %w", ap, err)
		}
		sink = s
	}

	cfg := Config{
		Dir:    dir,
		Policy: eng,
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
		Audit:   sink,
		Timeout: timeout,
		Output: OutputConfig{
			MaxBytes:      fc.Output.MaxBytes,
			MaxLines:      fc.Output.MaxLines,
			ArtifactDir:   fc.Output.ArtifactDir,
			MaxSpillBytes: fc.Output.MaxSpillBytes,
			Sanitize:      fc.Output.Sanitize,
			DisableMarker: fc.Output.DisableMarker,
		},
	}
	return cfg, eng, nil
}

func parseFileCategory(s string) (CommandCategory, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "readonly", "read-only":
		return CategoryReadOnly, true
	case "mutating":
		return CategoryMutating, true
	case "destructive":
		return CategoryDestructive, true
	case "network":
		return CategoryNetwork, true
	case "exec_wrapper", "exec-wrapper":
		return CategoryExecWrapper, true
	default:
		return CategoryUnknown, false
	}
}
