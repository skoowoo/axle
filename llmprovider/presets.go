package llmprovider

import (
	"net/http"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// ClientConfig holds standard credentials and transport options for built-in official providers.
// BaseURL is optional and primarily intended for Go SDK callers (custom gateways or test mocks).
type ClientConfig struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
}

type (
	DeepSeekConfig  = ClientConfig
	AnthropicConfig = ClientConfig
	OpenAIConfig    = ClientConfig
	GeminiConfig    = ClientConfig
)

var (
	deepSeekPresetModels = []runtime.ModelInfo{
		{ID: "deepseek-flash", Provider: "deepseek", Label: "DeepSeek Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "deepseek-v4-pro", Provider: "deepseek", Label: "DeepSeek V4 Pro", ContextWindow: 1_000_000, Reasoning: true},
		{ID: "deepseek-chat", Provider: "deepseek", Label: "DeepSeek Chat", ContextWindow: 128_000, Reasoning: false},
		{ID: "deepseek-reasoner", Provider: "deepseek", Label: "DeepSeek Reasoner", ContextWindow: 128_000, Reasoning: true},
	}
	anthropicPresetModels = []runtime.ModelInfo{
		{ID: "claude-sonnet-4-5", Provider: "anthropic", Label: "Claude Sonnet 4.5", ContextWindow: 200_000, Vision: true, Reasoning: true},
		{ID: "claude-opus-4-5", Provider: "anthropic", Label: "Claude Opus 4.5", ContextWindow: 200_000, Vision: true, Reasoning: true},
		{ID: "claude-haiku-4-5", Provider: "anthropic", Label: "Claude Haiku 4.5", ContextWindow: 200_000, Vision: true, Reasoning: true},
	}
	openAIPresetModels = []runtime.ModelInfo{
		{ID: "gpt-5", Provider: "openai", Label: "GPT-5", ContextWindow: 400_000, Vision: true, Reasoning: true},
		{ID: "gpt-5-mini", Provider: "openai", Label: "GPT-5 Mini", ContextWindow: 400_000, Vision: true, Reasoning: true},
		{ID: "o4-mini", Provider: "openai", Label: "o4-mini", ContextWindow: 200_000, Vision: true, Reasoning: true},
	}
	geminiPresetModels = []runtime.ModelInfo{
		{ID: "gemini-2.5-pro", Provider: "gemini", Label: "Gemini 2.5 Pro", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "gemini-2.5-flash", Provider: "gemini", Label: "Gemini 2.5 Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
	}
	openCodeGoPresetModels = []runtime.ModelInfo{
		{ID: "deepseek-v4.1-flash", Provider: "opencode-go", Label: "DeepSeek V4.1 Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "muse-ember-1.1", Provider: "opencode-go", Label: "Muse Ember 1.1", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "kimi-k3", Provider: "opencode-go", Label: "Kimi K3", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "kimi-k3.1-pro", Provider: "opencode-go", Label: "Kimi K3.1 Pro", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "kimi-k3.2-flash", Provider: "opencode-go", Label: "Kimi K3.2 Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "glm-5.3", Provider: "opencode-go", Label: "GLM 5.3", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "glm-5.4", Provider: "opencode-go", Label: "GLM 5.4", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "minimax-m3", Provider: "opencode-go", Label: "MiniMax M3", ContextWindow: 1_000_000, Reasoning: true},
		{ID: "qwen3.8-max", Provider: "opencode-go", Label: "Qwen 3.8 Max", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		{ID: "qwen3.8-flash", Provider: "opencode-go", Label: "Qwen 3.8 Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
	}
	builtinPresetGroups = [][]runtime.ModelInfo{
		deepSeekPresetModels,
		anthropicPresetModels,
		openAIPresetModels,
		geminiPresetModels,
		openCodeGoPresetModels,
	}
)

// NewDeepSeek creates a DeepSeek official API LLM provider.
func NewDeepSeek(cfg DeepSeekConfig) *HTTPProvider {
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.deepseek.com"
	}
	return NewHTTPProvider(HTTPConfig{
		ID:           "deepseek",
		BaseURL:      base,
		DefaultModel: "deepseek-flash",
		Auth:         BearerAuth("deepseek", cfg.APIKey),
		Codec:        OpenAICodec{ProviderID: "deepseek", Dialect: DialectDeepSeek},
		HTTPClient:   cfg.HTTPClient,
		Models:       deepSeekPresetModels,
	})
}

// NewOpenAI creates an OpenAI official API LLM provider.
func NewOpenAI(cfg OpenAIConfig) *HTTPProvider {
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	return NewHTTPProvider(HTTPConfig{
		ID:           "openai",
		BaseURL:      base,
		DefaultModel: "gpt-5",
		Auth:         BearerAuth("openai", cfg.APIKey),
		Codec:        OpenAICodec{ProviderID: "openai", Dialect: DialectOpenAI},
		HTTPClient:   cfg.HTTPClient,
		Models:       openAIPresetModels,
	})
}

// OpenAICompatConfig configures an arbitrary OpenAI-compatible HTTP endpoint
// (such as Ollama, vLLM, LiteLLM, or a corporate LLM gateway).
type OpenAICompatConfig struct {
	ProviderID   string // defaults to "compat"
	APIKey       string // optional; omitted when empty
	BaseURL      string
	DefaultModel string
	Dialect      *OpenAIDialect
	HTTPClient   *http.Client
	Models       []runtime.ModelInfo
}

// NewOpenAICompat creates a provider for an arbitrary OpenAI-compatible endpoint.
func NewOpenAICompat(cfg OpenAICompatConfig) *HTTPProvider {
	id := cfg.ProviderID
	if id == "" {
		id = "compat"
	}
	dialect := DialectCompat
	if cfg.Dialect != nil {
		dialect = *cfg.Dialect
	}
	return NewHTTPProvider(HTTPConfig{
		ID:           id,
		BaseURL:      cfg.BaseURL,
		DefaultModel: cfg.DefaultModel,
		Auth:         OptionalBearerAuth(cfg.APIKey),
		Codec:        OpenAICodec{ProviderID: id, Dialect: dialect},
		HTTPClient:   cfg.HTTPClient,
		Models:       cfg.Models,
	})
}

// lookupKnownPresetModel looks up static metadata by bare model ID across all built-in
// official presets without allocating HTTP providers or transports.
func lookupKnownPresetModel(modelID string) (runtime.ModelInfo, bool) {
	bare := strings.TrimSpace(modelID)
	if bare == "" {
		return runtime.ModelInfo{}, false
	}
	if _, after, ok := strings.Cut(bare, "/"); ok && after != "" {
		bare = after
	}
	lower := strings.ToLower(bare)
	for _, group := range builtinPresetGroups {
		for _, m := range group {
			if strings.ToLower(m.ID) == lower {
				return m, true
			}
		}
	}
	return runtime.ModelInfo{}, false
}
