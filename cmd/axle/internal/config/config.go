package config

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"
	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

type ProviderKeyConfig struct {
	APIKey string `toml:"api_key"`
}

type SubAgentConfig struct {
	Enabled   *bool  `toml:"enabled"`
	Model     string `toml:"model"`
	Reasoning string `toml:"reasoning"`
	MaxSteps  int    `toml:"max_steps"`
}

// IsEnabled reports whether the built-in subagent tool is enabled (defaults to true).
func (c SubAgentConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

type Config struct {
	DefaultModel string `toml:"default_model"`
	DataDir      string `toml:"data_dir"`

	DeepSeek   ProviderKeyConfig `toml:"deepseek"`
	Anthropic  ProviderKeyConfig `toml:"anthropic"`
	OpenAI     ProviderKeyConfig `toml:"openai"`
	Google     ProviderKeyConfig `toml:"google"`
	OpenCodeGo ProviderKeyConfig `toml:"opencode-go"`

	Compat struct {
		APIKey  string `toml:"api_key"`
		BaseURL string `toml:"base_url"`
		Model   string `toml:"model"`
	} `toml:"compat"`

	SubAgent   SubAgentConfig                    `toml:"subagent"`
	MCPServers map[string]mcpclient.ServerConfig `toml:"mcp_servers"`
}

func ConfigPath() (string, error) {
	if envPath := strings.TrimSpace(os.Getenv("AXLE_CONFIG")); envPath != "" {
		return agsh.ExpandHome(envPath), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "axle", "config.toml"), nil
}

// PolicyConfigPath returns axle's user-level permission policy path (~/.config/axle/policy.json).
func PolicyConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "axle", "policy.json"), nil
}

// ProjectPolicyConfigPath returns the workspace-local permission policy path (<cwd>/.axle/policy.json).
func ProjectPolicyConfigPath(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	return filepath.Join(cwd, ".axle", "policy.json")
}

// SaveDefaultModel persists default_model into config.toml while preserving all other fields.
func SaveDefaultModel(model string) error {
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	return SaveDefaultModelAt(p, model)
}

func SaveDefaultModelAt(path, model string) error {
	return mutateConfigTOML(path, func(doc map[string]any) {
		doc["default_model"] = model
	})
}

func SaveMCPServer(sc mcpclient.ServerConfig) error {
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	return SaveMCPServerAt(p, sc)
}

func SaveMCPServerAt(path string, sc mcpclient.ServerConfig) error {
	return mutateConfigTOML(path, func(doc map[string]any) {
		servers, _ := doc["mcp_servers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		entry := map[string]any{}
		if sc.Type != "" {
			entry["type"] = sc.Type
		}
		if sc.URL != "" {
			entry["url"] = sc.URL
		}
		if len(sc.Headers) > 0 {
			entry["headers"] = sc.Headers
		}
		if sc.Command != "" {
			entry["command"] = sc.Command
		}
		if len(sc.Args) > 0 {
			entry["args"] = sc.Args
		}
		if len(sc.Env) > 0 {
			entry["env"] = sc.Env
		}
		if len(sc.AllowTools) > 0 {
			entry["allow_tools"] = sc.AllowTools
		}
		if len(sc.DenyTools) > 0 {
			entry["deny_tools"] = sc.DenyTools
		}
		if sc.EnableNotifications {
			entry["enable_notifications"] = true
		}
		if sc.TimeoutSeconds > 0 {
			entry["timeout_seconds"] = sc.TimeoutSeconds
		}
		servers[sc.Name] = entry
		doc["mcp_servers"] = servers
	})
}

func RemoveMCPServer(name string) (bool, error) {
	p, err := ConfigPath()
	if err != nil {
		return false, err
	}
	return RemoveMCPServerAt(p, name)
}

func RemoveMCPServerAt(path, name string) (bool, error) {
	removed := false
	err := mutateConfigTOML(path, func(doc map[string]any) {
		servers, _ := doc["mcp_servers"].(map[string]any)
		if servers == nil {
			return
		}
		if _, ok := servers[name]; ok {
			delete(servers, name)
			removed = true
			if len(servers) == 0 {
				delete(doc, "mcp_servers")
			} else {
				doc["mcp_servers"] = servers
			}
		}
	})
	return removed, err
}

// SavePolicyAllow persists a TUI approval scope (e.g. "bash:go test", "edit", "write")
// directly into an policy.json policy file so TUI and headless share one source of truth.
func SavePolicyAllow(path, scopeKey string) error {
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" || strings.TrimSpace(path) == "" {
		return nil
	}
	return permission.MutatePolicyFile(path, func(fc *permission.PolicyConfig) {
		if fc.Command.Default == "" && fc.Path.DefaultWrite == "" && fc.Path.Root == "" &&
			!fc.Command.DenyCatastrophicRM &&
			len(fc.Command.Deny) == 0 && len(fc.Command.Allow) == 0 && len(fc.Path.AllowWrite) == 0 {
			// Seed a brand-new policy.json from Axle's standard preset so
			// saving a single allow scope never strips default guardrails.
			if preset, ok := permission.Preset(permission.ModeStandard); ok {
				*fc = preset
			}
		}
		if fc.Command.Default == "" {
			fc.Command.Default = "allow"
		}
		if fc.Path.DefaultWrite == "" {
			fc.Path.DefaultWrite = "allow"
		}
		if fc.Path.Root == "" {
			fc.Path.Root = "."
		}
		if prefix, ok := strings.CutPrefix(scopeKey, "bash:"); ok {
			prefix = strings.TrimSpace(prefix)
			if prefix == "" {
				return
			}
			// Remove any matching Ask rule so the persisted Allow actually takes effect on reload.
			if len(fc.Command.Ask) > 0 {
				kept := fc.Command.Ask[:0]
				for _, existing := range fc.Command.Ask {
					if strings.TrimSpace(existing) != prefix {
						kept = append(kept, existing)
					}
				}
				fc.Command.Ask = kept
			}
			for _, existing := range fc.Command.Allow {
				if existing == prefix {
					return
				}
			}
			fc.Command.Allow = append(fc.Command.Allow, prefix)
			sort.Strings(fc.Command.Allow)
			return
		}
		if scopeKey == "edit" || scopeKey == "write" {
			for _, existing := range fc.Path.AllowWrite {
				if existing == "." {
					return
				}
			}
			fc.Path.AllowWrite = append(fc.Path.AllowWrite, ".")
		}
	})
}

var configFileMu sync.Mutex

func mutateConfigTOML(path string, fn func(doc map[string]any)) error {
	configFileMu.Lock()
	defer configFileMu.Unlock()

	doc := map[string]any{}
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		if err := toml.Unmarshal(b, &doc); err != nil {
			return err
		}
	}
	fn(doc)
	out, err := toml.Marshal(doc)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Atomic write (temp file in same directory + rename) so crashes never truncate config.toml.
	tmp, err := os.CreateTemp(dir, ".config-*.toml.tmp")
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

// DefaultSkillDirs returns the skill search directories used by the CLI reference host
// in precedence order: explicit --skills-dir overrides first, then project-local
// (.agents/skills), then user-level (~/.agents/skills).
func DefaultSkillDirs(cwd string, extra ...string) []string {
	raw := make([]string, 0, len(extra)+2)
	raw = append(raw, extra...)
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		raw = append(raw, filepath.Join(cwd, ".agents", "skills"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		raw = append(raw, filepath.Join(home, ".agents", "skills"))
	}
	seen := make(map[string]struct{}, len(raw))
	dirs := make([]string, 0, len(raw))
	for _, d := range raw {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		cleaned := filepath.Clean(d)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		dirs = append(dirs, cleaned)
	}
	return dirs
}

// MergeMCPServers combines persisted config servers with per-run overrides (overrides win by name).
func MergeMCPServers(base map[string]mcpclient.ServerConfig, overrides []mcpclient.ServerConfig) []mcpclient.ServerConfig {
	merged := make(map[string]mcpclient.ServerConfig, len(base)+len(overrides))
	for name, sc := range base {
		if sc.Name == "" {
			sc.Name = name
		}
		merged[sc.Name] = sc
	}
	for _, sc := range overrides {
		merged[sc.Name] = sc
	}
	names := make([]string, 0, len(merged))
	for name := range merged {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]mcpclient.ServerConfig, 0, len(names))
	for _, name := range names {
		out = append(out, merged[name])
	}
	return out
}

func OpenSessionStore(cfg Config) (*session.JSONLStore, error) {
	if cfg.DataDir == "" {
		return nil, nil
	}
	return session.NewJSONLStore(filepath.Join(cfg.DataDir, "sessions"))
}

func Load() Config {
	return LoadWithEnv(nil)
}

// LoadStrict loads ~/.config/axle/config.toml overlaid with process env and returns
// an error if an existing config.toml file contains invalid TOML syntax.
func LoadStrict() (Config, error) {
	return LoadWithBaseStrict(Config{}, nil)
}

// LoadWithEnv loads ~/.config/axle/config.toml overlaid with process env and optional overrides.
func LoadWithEnv(overrides map[string]string) Config {
	return LoadWithBase(Config{}, overrides)
}

// LoadWithBase loads ~/.config/axle/config.toml, overlays non-empty fields from base,
// then overlays process environment variables and optional per-run overrides.
func LoadWithBase(base Config, overrides map[string]string) Config {
	cfg, _ := LoadWithBaseStrict(base, overrides)
	return cfg
}

// LoadWithBaseStrict is like LoadWithBase but surfaces TOML parse errors for an existing config.toml.
func LoadWithBaseStrict(base Config, overrides map[string]string) (Config, error) {
	var cfg Config
	var parseErr error
	if p, err := ConfigPath(); err == nil {
		if b, err := os.ReadFile(p); err == nil {
			if err := toml.Unmarshal(b, &cfg); err != nil {
				parseErr = fmt.Errorf("parse %s: %w", p, err)
			}
		}
	}
	mergeConfig(&cfg, base)
	if home, err := os.UserHomeDir(); err == nil {
		if cfg.DataDir == "" {
			cfg.DataDir = filepath.Join(home, ".local", "share", "axle")
		}
	}
	getEnv := func(key string) string {
		if overrides != nil {
			if v, ok := overrides[key]; ok && v != "" {
				return v
			}
		}
		return os.Getenv(key)
	}
	if envDataDir := strings.TrimSpace(getEnv("AXLE_DATA_DIR")); envDataDir != "" {
		cfg.DataDir = agsh.ExpandHome(envDataDir)
	} else if cfg.DataDir != "" {
		cfg.DataDir = agsh.ExpandHome(cfg.DataDir)
	}
	rc := cfg.RouterConfig(nil).OverlayEnv(getEnv)
	cfg.applyRouterConfig(rc)
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = "deepseek/deepseek-flash"
	}
	if r := strings.TrimSpace(cfg.SubAgent.Reasoning); r != "" && parseErr == nil {
		if _, ok := runtime.ParseReasoningEffort(r); !ok {
			parseErr = fmt.Errorf("invalid subagent.reasoning %q (want none|low|medium|high|max)", r)
		}
	}
	return cfg, parseErr
}

func (c *Config) applyRouterConfig(rc provider.RouterConfig) {
	c.DefaultModel = rc.DefaultModel
	c.DeepSeek.APIKey = rc.DeepSeek.APIKey
	c.Anthropic.APIKey = rc.Anthropic.APIKey
	c.OpenAI.APIKey = rc.OpenAI.APIKey
	c.Google.APIKey = rc.Google.APIKey
	c.OpenCodeGo.APIKey = rc.OpenCodeGo.APIKey
	c.Compat.APIKey = rc.Compat.APIKey
	c.Compat.BaseURL = rc.Compat.BaseURL
	c.Compat.Model = rc.Compat.Model
}

func mergeConfig(dst *Config, src Config) {
	if src.DataDir != "" {
		dst.DataDir = src.DataDir
	}
	dst.applyRouterConfig(dst.RouterConfig(nil).Merge(src.RouterConfig(nil)))
	if src.SubAgent.Enabled != nil {
		b := *src.SubAgent.Enabled
		dst.SubAgent.Enabled = &b
	}
	if src.SubAgent.Model != "" {
		dst.SubAgent.Model = src.SubAgent.Model
	}
	if src.SubAgent.Reasoning != "" {
		dst.SubAgent.Reasoning = src.SubAgent.Reasoning
	}
	if src.SubAgent.MaxSteps > 0 {
		dst.SubAgent.MaxSteps = src.SubAgent.MaxSteps
	}
	if len(src.MCPServers) > 0 {
		if dst.MCPServers == nil {
			dst.MCPServers = map[string]mcpclient.ServerConfig{}
		}
		for k, v := range src.MCPServers {
			dst.MCPServers[k] = v
		}
	}
}

// HasProvider reports whether at least one model provider is configured.
func (c Config) HasProvider() bool {
	return c.RouterConfig(nil).HasProvider()
}

// RouterConfig converts a CLI Config into a pure-Go provider.RouterConfig.
func (c Config) RouterConfig(client *http.Client) provider.RouterConfig {
	return provider.RouterConfig{
		DefaultModel: c.DefaultModel,
		HTTPClient:   client,
		DeepSeek:     provider.EndpointConfig{APIKey: c.DeepSeek.APIKey},
		Anthropic:    provider.EndpointConfig{APIKey: c.Anthropic.APIKey},
		OpenAI:       provider.EndpointConfig{APIKey: c.OpenAI.APIKey},
		Google:       provider.EndpointConfig{APIKey: c.Google.APIKey},
		OpenCodeGo:   provider.EndpointConfig{APIKey: c.OpenCodeGo.APIKey},
		Compat:       provider.EndpointConfig{APIKey: c.Compat.APIKey, BaseURL: c.Compat.BaseURL, Model: c.Compat.Model},
	}
}

func ParseMCPConfigJSON(raw string) ([]mcpclient.ServerConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var doc struct {
		MCPServers map[string]mcpclient.ServerConfig `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err == nil && len(doc.MCPServers) > 0 {
		out := make([]mcpclient.ServerConfig, 0, len(doc.MCPServers))
		for name, sc := range doc.MCPServers {
			if sc.Name == "" {
				sc.Name = name
			}
			out = append(out, sc)
		}
		return out, nil
	}
	var list []mcpclient.ServerConfig
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	return list, nil
}
