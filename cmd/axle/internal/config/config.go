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
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	sessionstore "github.com/skoowoo/axle/session/store"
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
	Gemini     ProviderKeyConfig `toml:"gemini"`
	Google     ProviderKeyConfig `toml:"google"` // legacy alias for [gemini]
	OpenCodeGo ProviderKeyConfig `toml:"opencode-go"`

	Compat struct {
		APIKey  string `toml:"api_key"`
		BaseURL string `toml:"base_url"`
		Model   string `toml:"model"`
	} `toml:"compat"`

	SubAgent   SubAgentConfig             `toml:"subagent"`
	MCPServers map[string]MCPServerConfig `toml:"mcp_servers"`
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

// RulesPath returns axle's user-level permission rules path (~/.config/axle/permissions.json).
func RulesPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "axle", "permissions.json"), nil
}

// ProjectRulesPath returns the workspace-local permission rules path (<cwd>/.axle/permissions.json).
func ProjectRulesPath(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	return filepath.Join(cwd, ".axle", "permissions.json")
}

// ProjectLegacyRulesPath returns the legacy workspace-local rules path (<cwd>/.axle/policy.json).
func ProjectLegacyRulesPath(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	return filepath.Join(cwd, ".axle", "policy.json")
}

// ProviderSetup holds credentials and defaults collected during interactive setup.
type ProviderSetup struct {
	ProviderID   string
	APIKey       string
	BaseURL      string
	Model        string
	DefaultModel string
}

// SaveProvider persists provider credentials and optional default_model into config.toml
// while preserving all other fields.
func SaveProvider(setup ProviderSetup) error {
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	return SaveProviderAt(p, setup)
}

// SaveProviderAt persists provider credentials and optional default_model at path.
func SaveProviderAt(path string, setup ProviderSetup) error {
	pid := strings.TrimSpace(setup.ProviderID)
	if pid == "" {
		return fmt.Errorf("provider ID is required")
	}
	return mutateConfigTOML(path, func(doc map[string]any) {
		sec, _ := doc[pid].(map[string]any)
		if sec == nil {
			sec = map[string]any{}
		}
		if key := strings.TrimSpace(setup.APIKey); key != "" {
			sec["api_key"] = key
		}
		if pid == "compat" {
			if base := strings.TrimSpace(setup.BaseURL); base != "" {
				sec["base_url"] = base
			}
			if m := strings.TrimSpace(setup.Model); m != "" {
				sec["model"] = m
			}
		}
		if len(sec) > 0 {
			doc[pid] = sec
		}
		if dm := strings.TrimSpace(setup.DefaultModel); dm != "" {
			doc["default_model"] = dm
		}
	})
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
		if sc.EnableNotifications {
			entry["enable_notifications"] = true
		}
		if sc.Timeout > 0 {
			entry["timeout_seconds"] = int(sc.Timeout / time.Second)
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

// SaveRulesAllow persists a TUI command approval scope (e.g. "bash:go test")
// as a minimal delta inside permissions.json without flattening mode presets.
func SaveRulesAllow(path, scopeKey string) error {
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" || strings.TrimSpace(path) == "" {
		return nil
	}
	prefix, ok := strings.CutPrefix(scopeKey, "bash:")
	if !ok {
		return nil
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return nil
	}
	return permission.MutateRulesFile(path, func(fc *permission.Rules) {
		// Remove any matching explicit Ask rule so the persisted Allow takes effect on reload.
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
func MergeMCPServers(base map[string]MCPServerConfig, overrides []mcpclient.ServerConfig) []mcpclient.ServerConfig {
	merged := make(map[string]mcpclient.ServerConfig, len(base)+len(overrides))
	for name, sc := range base {
		client := sc.ClientConfig()
		if client.Name == "" {
			client.Name = name
		}
		merged[client.Name] = client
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

func OpenSessionStore(cfg Config) (sessionstore.Directory, error) {
	if cfg.DataDir == "" {
		return nil, nil
	}
	return sessionstore.NewJSONLStore(filepath.Join(cfg.DataDir, "sessions"))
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

func (c *Config) applyRouterConfig(rc llmprovider.RouterConfig) {
	c.DefaultModel = rc.DefaultModel
	c.DeepSeek.APIKey = rc.DeepSeek.APIKey
	c.Anthropic.APIKey = rc.Anthropic.APIKey
	c.OpenAI.APIKey = rc.OpenAI.APIKey
	c.Gemini.APIKey = rc.Gemini.APIKey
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
			dst.MCPServers = map[string]MCPServerConfig{}
		}
		for k, v := range src.MCPServers {
			dst.MCPServers[k] = v
		}
	}
}

// HasLLMProvider reports whether at least one LLM provider is configured.
func (c Config) HasLLMProvider() bool {
	return c.RouterConfig(nil).HasLLMProvider()
}

// RouterConfig converts a CLI Config into a pure-Go llmprovider.RouterConfig.
func (c Config) RouterConfig(client *http.Client) llmprovider.RouterConfig {
	return llmprovider.RouterConfig{
		DefaultModel: c.DefaultModel,
		HTTPClient:   client,
		DeepSeek:     llmprovider.EndpointConfig{APIKey: c.DeepSeek.APIKey},
		Anthropic:    llmprovider.EndpointConfig{APIKey: c.Anthropic.APIKey},
		OpenAI:       llmprovider.EndpointConfig{APIKey: c.OpenAI.APIKey},
		Gemini:       llmprovider.EndpointConfig{APIKey: firstNonEmpty(c.Gemini.APIKey, c.Google.APIKey)},
		Google:       llmprovider.EndpointConfig{APIKey: c.Google.APIKey},
		OpenCodeGo:   llmprovider.EndpointConfig{APIKey: c.OpenCodeGo.APIKey},
		Compat:       llmprovider.EndpointConfig{APIKey: c.Compat.APIKey, BaseURL: c.Compat.BaseURL, Model: c.Compat.Model},
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func ParseMCPConfigJSON(raw string) ([]mcpclient.ServerConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var doc struct {
		MCPServers map[string]MCPServerConfig `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err == nil && len(doc.MCPServers) > 0 {
		out := make([]mcpclient.ServerConfig, 0, len(doc.MCPServers))
		for name, sc := range doc.MCPServers {
			client := sc.ClientConfig()
			if client.Name == "" {
				client.Name = name
			}
			out = append(out, client)
		}
		return out, nil
	}
	var list []MCPServerConfig
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	out := make([]mcpclient.ServerConfig, 0, len(list))
	for _, sc := range list {
		out = append(out, sc.ClientConfig())
	}
	return out, nil
}
