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

// FileConfig is Axle's single declarative JSON policy & shell configuration
// schema (.axle/agsh.json or ~/.config/axle/agsh.json).
//
// There is no "mode" field: every policy is expressed directly through
// explicit rules (Deny > Ask > Allow) plus two orthogonal default actions
// (command.default and path.default_write). Use Preset(mode) to start from
// one of Axle's four built-in presets.
type FileConfig struct {
	Cwd      string                 `json:"cwd,omitempty"`
	Timeout  string                 `json:"timeout,omitempty"`
	Command  CommandFileConfig      `json:"command,omitempty"`
	Path     PathFileConfig         `json:"path,omitempty"`
	Env      agsh.EnvFileConfig     `json:"env,omitempty"`
	Sandbox  agsh.SandboxFileConfig `json:"sandbox,omitempty"`
	Output   agsh.OutputFileConfig  `json:"output,omitempty"`
	AuditLog string                 `json:"audit_log,omitempty"`
}

type CommandFileConfig struct {
	Default            string            `json:"default,omitempty"` // "allow" | "ask" (default) | "deny"
	Allow              []string          `json:"allow,omitempty"`
	Ask                []string          `json:"ask,omitempty"`
	Deny               []string          `json:"deny,omitempty"`
	AllowCategories    []string          `json:"allow_categories,omitempty"`
	AskCategories      []string          `json:"ask_categories,omitempty"`
	DenyCategories     []string          `json:"deny_categories,omitempty"`
	Classify           map[string]string `json:"classify,omitempty"`
	DenyCatastrophicRM bool              `json:"deny_catastrophic_rm,omitempty"`
}

type PathFileConfig struct {
	DefaultWrite       string   `json:"default_write,omitempty"` // "allow" | "ask" (default) | "deny"
	Root               string   `json:"root,omitempty"`
	RestrictReads      bool     `json:"restrict_reads,omitempty"`
	AllowRead          []string `json:"allow_read,omitempty"`
	AllowWrite         []string `json:"allow_write,omitempty"`
	DenyRead           []string `json:"deny_read,omitempty"`
	DenyWrite          []string `json:"deny_write,omitempty"`
	AskRead            []string `json:"ask_read,omitempty"`
	AskWrite           []string `json:"ask_write,omitempty"`
	DenySensitivePaths bool     `json:"deny_sensitive_paths,omitempty"`
}

// ParseConfig strictly decodes JSON bytes into a FileConfig (rejecting unknown fields).
func ParseConfig(data []byte) (FileConfig, error) {
	var cfg FileConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return FileConfig{}, fmt.Errorf("parse policy config: %w", err)
	}
	return cfg, nil
}

// LoadConfigFile explicitly reads and parses a JSON policy file from path.
func LoadConfigFile(path string) (FileConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return FileConfig{}, fmt.Errorf("read policy config %q: %w", path, err)
	}
	cfg, err := ParseConfig(raw)
	if err != nil {
		return FileConfig{}, fmt.Errorf("parse policy config %q: %w", path, err)
	}
	return cfg, nil
}

var configFileMu sync.Mutex

// MutateConfigFile loads path (or starts from a zero FileConfig if missing),
// applies fn, and atomically writes the formatted JSON back to path.
func MutateConfigFile(path string, fn func(*FileConfig)) error {
	configFileMu.Lock()
	defer configFileMu.Unlock()

	var cfg FileConfig
	raw, err := os.ReadFile(path)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		cfg, err = ParseConfig(raw)
		if err != nil {
			return fmt.Errorf("parse policy config %q: %w", path, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read policy config %q: %w", path, err)
	}

	if fn != nil {
		fn(&cfg)
	}

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode policy config: %w", err)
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

// BuildEngine compiles FileConfig into a live *Engine anchored at dir.
func (fc FileConfig) BuildEngine(dir string) (*Engine, error) {
	cmdDef := runtime.PermissionAsk
	if raw := strings.TrimSpace(fc.Command.Default); raw != "" {
		a, ok := parseAction(raw)
		if !ok {
			return nil, fmt.Errorf("invalid command.default %q (want allow, ask, or deny)", raw)
		}
		cmdDef = a
	}
	writeDef := runtime.PermissionAsk
	if raw := strings.TrimSpace(fc.Path.DefaultWrite); raw != "" {
		a, ok := parseAction(raw)
		if !ok {
			return nil, fmt.Errorf("invalid path.default_write %q (want allow, ask, or deny)", raw)
		}
		writeDef = a
	}

	readOnly := writeDef == runtime.PermissionDeny
	pg := fc.toAgshFileConfig(readOnly).BuildPathGuard(dir, readOnly)

	var askPathRules []PathRule
	for _, p := range fc.Path.AskRead {
		askPathRules = append(askPathRules, PathRule{Action: runtime.PermissionAsk, Op: agsh.FileReadAny, Path: p})
	}
	for _, p := range fc.Path.AskWrite {
		askPathRules = append(askPathRules, PathRule{Action: runtime.PermissionAsk, Op: agsh.FileWrite, Path: p})
	}

	var cls *agsh.Classifier
	if len(fc.Command.Classify) > 0 {
		cls = agsh.DefaultClassifier().Clone()
		for cmd, catStr := range fc.Command.Classify {
			cat, ok := agsh.ParseCommandCategory(catStr)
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
			Action: runtime.PermissionDeny,
			Match: func(req agsh.CommandRequest) bool {
				return agsh.IsCatastrophicRM(req.Argv)
			},
			Reason: "catastrophic recursive rm target denied",
		})
	}
	for _, p := range fc.Command.Deny {
		rules = append(rules, Rule{Action: runtime.PermissionDeny, Prefix: p})
	}
	for _, p := range fc.Command.Ask {
		rules = append(rules, Rule{Action: runtime.PermissionAsk, Prefix: p})
	}
	for _, p := range fc.Command.Allow {
		rules = append(rules, Rule{Action: runtime.PermissionAllow, Prefix: p})
	}
	addCatRules := func(action runtime.PermissionAction, list []string) error {
		for _, s := range list {
			cat, ok := agsh.ParseCommandCategory(s)
			if !ok {
				return fmt.Errorf("invalid command category %q", s)
			}
			rules = append(rules, Rule{Action: action, Category: cat})
		}
		return nil
	}
	if err := addCatRules(runtime.PermissionDeny, fc.Command.DenyCategories); err != nil {
		return nil, err
	}
	if err := addCatRules(runtime.PermissionAsk, fc.Command.AskCategories); err != nil {
		return nil, err
	}
	if err := addCatRules(runtime.PermissionAllow, fc.Command.AllowCategories); err != nil {
		return nil, err
	}

	return NewEngine(EngineConfig{
		Cwd:            dir,
		DefaultCommand: cmdDef,
		DefaultWrite:   writeDef,
		Rules:          rules,
		PathRules:      askPathRules,
		PathGuard:      pg,
		Classifier:     cls,
	}), nil
}

func (fc FileConfig) toAgshFileConfig(readOnly bool) agsh.FileConfig {
	return agsh.FileConfig{
		Cwd:      fc.Cwd,
		Timeout:  fc.Timeout,
		ReadOnly: readOnly,
		Path: agsh.PathFileConfig{
			Root:               fc.Path.Root,
			RestrictReads:      fc.Path.RestrictReads,
			AllowRead:          fc.Path.AllowRead,
			AllowWrite:         fc.Path.AllowWrite,
			DenyRead:           fc.Path.DenyRead,
			DenyWrite:          fc.Path.DenyWrite,
			DenySensitivePaths: fc.Path.DenySensitivePaths,
		},
		Env:      fc.Env,
		Sandbox:  fc.Sandbox,
		Output:   fc.Output,
		AuditLog: fc.AuditLog,
	}
}

// BuildShellConfig projects FileConfig's runtime/sandbox/env/output/audit
// settings onto agsh.FileConfig and delegates compilation to
// agsh.FileConfig.BuildConfigWithPathGuard, reusing eng's already-compiled
// PathGuard and Classifier with zero duplicate compilation.
func (fc FileConfig) BuildShellConfig(dir string, eng *Engine) (agsh.Config, error) {
	readOnly := eng != nil && eng.IsReadOnly()
	var pg *agsh.PathGuard
	if eng != nil {
		pg = eng.PathGuard()
	}
	cfg, err := fc.toAgshFileConfig(readOnly).BuildConfigWithPathGuard(dir, readOnly, pg)
	if err != nil {
		return agsh.Config{}, err
	}
	if eng != nil {
		cfg.Classifier = eng.Classifier()
	}
	return cfg, nil
}

func parseAction(s string) (runtime.PermissionAction, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "allow":
		return runtime.PermissionAllow, true
	case "ask":
		return runtime.PermissionAsk, true
	case "deny":
		return runtime.PermissionDeny, true
	default:
		return "", false
	}
}
