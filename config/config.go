package config

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"
	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/session"
)

type Config struct {
	DefaultModel string `toml:"default_model"`
	DataDir      string `toml:"data_dir"`

	DeepSeek struct {
		APIKey  string `toml:"api_key"`
		BaseURL string `toml:"base_url"`
	} `toml:"deepseek"`

	Anthropic struct {
		APIKey  string `toml:"api_key"`
		BaseURL string `toml:"base_url"`
	} `toml:"anthropic"`

	OpenAI struct {
		APIKey  string `toml:"api_key"`
		BaseURL string `toml:"base_url"`
	} `toml:"openai"`

	Google struct {
		APIKey  string `toml:"api_key"`
		BaseURL string `toml:"base_url"`
	} `toml:"google"`

	Compat struct {
		APIKey  string `toml:"api_key"`
		BaseURL string `toml:"base_url"`
		Model   string `toml:"model"`
	} `toml:"compat"`

	MCPServers map[string]mcpclient.ServerConfig `toml:"mcp_servers"`
}

func ConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "axle", "config.toml"), nil
}

// AgshConfigPath returns axle's user-level agsh policy path (~/.config/axle/agsh.json).
func AgshConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "axle", "agsh.json"), nil
}

// ProjectAgshConfigPath returns the workspace-local agsh policy path (<cwd>/.axle/agsh.json).
func ProjectAgshConfigPath(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	return filepath.Join(cwd, ".axle", "agsh.json")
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

// SaveAgshAllow persists a TUI approval scope (e.g. "bash:go test", "edit", "write")
// directly into an agsh.json policy file so TUI and headless share one source of truth.
func SaveAgshAllow(path, scopeKey string) error {
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" || strings.TrimSpace(path) == "" {
		return nil
	}
	return agsh.MutateConfigFile(path, func(fc *agsh.FileConfig) {
		if fc.Mode == "" {
			fc.Mode = "safe"
		}
		if fc.Path.Root == "" {
			fc.Path.Root = "."
		}
		if prefix, ok := strings.CutPrefix(scopeKey, "bash:"); ok {
			prefix = strings.TrimSpace(prefix)
			if prefix == "" {
				return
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

// DefaultSkillDirs returns the skill search directories used by the CLI reference host.
func DefaultSkillDirs(cwd string, extra ...string) []string {
	dirs := append([]string{
		filepath.Join(cwd, ".agents", "skills"),
		filepath.Join(cwd, ".claude", "skills"),
	}, extra...)
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs,
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".claude", "skills"),
		)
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

// LoadWithEnv loads ~/.config/axle/config.toml overlaid with process env and optional overrides.
func LoadWithEnv(overrides map[string]string) Config {
	return LoadWithBase(Config{}, overrides)
}

// LoadWithBase loads ~/.config/axle/config.toml, overlays non-empty fields from base,
// then overlays process environment variables and optional per-run overrides.
func LoadWithBase(base Config, overrides map[string]string) Config {
	var cfg Config
	if p, err := ConfigPath(); err == nil {
		if b, err := os.ReadFile(p); err == nil {
			_ = toml.Unmarshal(b, &cfg)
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
	if v := getEnv("DEEPSEEK_API_KEY"); v != "" {
		cfg.DeepSeek.APIKey = v
	}
	if v := getEnv("DEEPSEEK_BASE_URL"); v != "" {
		cfg.DeepSeek.BaseURL = v
	}
	if v := getEnv("ANTHROPIC_API_KEY"); v != "" {
		cfg.Anthropic.APIKey = v
	}
	if v := getEnv("ANTHROPIC_BASE_URL"); v != "" {
		cfg.Anthropic.BaseURL = v
	}
	if v := getEnv("OPENAI_API_KEY"); v != "" {
		cfg.OpenAI.APIKey = v
	}
	if v := getEnv("OPENAI_BASE_URL"); v != "" {
		cfg.OpenAI.BaseURL = v
	}
	if v := getEnv("GEMINI_API_KEY"); v != "" {
		cfg.Google.APIKey = v
	}
	if v := getEnv("AXLE_COMPAT_BASE_URL"); v != "" {
		cfg.Compat.BaseURL = v
	}
	if v := getEnv("AXLE_COMPAT_API_KEY"); v != "" {
		cfg.Compat.APIKey = v
	}
	if v := getEnv("AXLE_MODEL"); v != "" {
		cfg.DefaultModel = v
	}
	if cfg.DefaultModel == "" {
		switch {
		case cfg.DeepSeek.APIKey != "":
			cfg.DefaultModel = "deepseek/deepseek-flash"
		case cfg.Anthropic.APIKey != "":
			cfg.DefaultModel = "anthropic/claude-sonnet-4-5"
		case cfg.OpenAI.APIKey != "":
			cfg.DefaultModel = "openai/gpt-5"
		case cfg.Google.APIKey != "":
			cfg.DefaultModel = "google/gemini-2.5-pro"
		case cfg.Compat.BaseURL != "":
			m := cfg.Compat.Model
			if m == "" {
				m = "default"
			}
			cfg.DefaultModel = "compat/" + m
		default:
			cfg.DefaultModel = "deepseek/deepseek-flash"
		}
	}
	return cfg
}

func mergeConfig(dst *Config, src Config) {
	if src.DefaultModel != "" {
		dst.DefaultModel = src.DefaultModel
	}
	if src.DataDir != "" {
		dst.DataDir = src.DataDir
	}
	if src.DeepSeek.APIKey != "" {
		dst.DeepSeek.APIKey = src.DeepSeek.APIKey
	}
	if src.DeepSeek.BaseURL != "" {
		dst.DeepSeek.BaseURL = src.DeepSeek.BaseURL
	}
	if src.Anthropic.APIKey != "" {
		dst.Anthropic.APIKey = src.Anthropic.APIKey
	}
	if src.Anthropic.BaseURL != "" {
		dst.Anthropic.BaseURL = src.Anthropic.BaseURL
	}
	if src.OpenAI.APIKey != "" {
		dst.OpenAI.APIKey = src.OpenAI.APIKey
	}
	if src.OpenAI.BaseURL != "" {
		dst.OpenAI.BaseURL = src.OpenAI.BaseURL
	}
	if src.Google.APIKey != "" {
		dst.Google.APIKey = src.Google.APIKey
	}
	if src.Google.BaseURL != "" {
		dst.Google.BaseURL = src.Google.BaseURL
	}
	if src.Compat.APIKey != "" {
		dst.Compat.APIKey = src.Compat.APIKey
	}
	if src.Compat.BaseURL != "" {
		dst.Compat.BaseURL = src.Compat.BaseURL
	}
	if src.Compat.Model != "" {
		dst.Compat.Model = src.Compat.Model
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
	return c.DeepSeek.APIKey != "" ||
		c.Anthropic.APIKey != "" ||
		c.OpenAI.APIKey != "" ||
		c.Google.APIKey != "" ||
		c.Compat.BaseURL != ""
}

// RouterConfig converts a CLI Config into a pure-Go provider.RouterConfig.
func (c Config) RouterConfig(client *http.Client) provider.RouterConfig {
	return provider.RouterConfig{
		DefaultModel: c.DefaultModel,
		HTTPClient:   client,
		DeepSeek:     provider.EndpointConfig{APIKey: c.DeepSeek.APIKey, BaseURL: c.DeepSeek.BaseURL},
		Anthropic:    provider.EndpointConfig{APIKey: c.Anthropic.APIKey, BaseURL: c.Anthropic.BaseURL},
		OpenAI:       provider.EndpointConfig{APIKey: c.OpenAI.APIKey, BaseURL: c.OpenAI.BaseURL},
		Google:       provider.EndpointConfig{APIKey: c.Google.APIKey, BaseURL: c.Google.BaseURL},
		Compat:       provider.EndpointConfig{APIKey: c.Compat.APIKey, BaseURL: c.Compat.BaseURL, Model: c.Compat.Model},
	}
}

func BuildRouter(cfg Config) *provider.Router {
	return BuildRouterWithClient(cfg, nil)
}

func BuildRouterWithClient(cfg Config, client *http.Client) *provider.Router {
	return provider.BuildRouter(cfg.RouterConfig(client))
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
