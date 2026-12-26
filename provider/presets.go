package provider

import (
	"net/http"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// ClientConfig holds standard credentials and transport options for built-in official providers.
// BaseURL is optional and primarily intended for Go SDK callers (custom gateways or test mocks).
type ClientConfig struct {
	APIKey  string
	BaseURL string
	Client  *http.Client
}

type (
	DeepSeekConfig  = ClientConfig
	AnthropicConfig = ClientConfig
	OpenAIConfig    = ClientConfig
	GeminiConfig    = ClientConfig
)

// NewDeepSeek creates a DeepSeek official API provider.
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
		Codec:        OpenAICodec{Dialect: DialectDeepSeek},
		HTTPClient:   cfg.Client,
		Models: []runtime.ModelInfo{
			{ID: "deepseek-flash", Provider: "deepseek", Label: "DeepSeek Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "deepseek-v4-pro", Provider: "deepseek", Label: "DeepSeek V4 Pro", ContextWindow: 1_000_000, Reasoning: true},
			{ID: "deepseek-chat", Provider: "deepseek", Label: "DeepSeek Chat", ContextWindow: 128_000, Reasoning: false},
			{ID: "deepseek-reasoner", Provider: "deepseek", Label: "DeepSeek Reasoner", ContextWindow: 128_000, Reasoning: true},
		},
	})
}

// NewOpenAI creates an OpenAI official API provider.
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
		Codec:        OpenAICodec{Dialect: DialectOpenAI},
		HTTPClient:   cfg.Client,
		Models: []runtime.ModelInfo{
			{ID: "gpt-5", Provider: "openai", Label: "GPT-5", ContextWindow: 400_000, Vision: true, Reasoning: true},
			{ID: "gpt-5-mini", Provider: "openai", Label: "GPT-5 Mini", ContextWindow: 400_000, Vision: true, Reasoning: true},
			{ID: "o4-mini", Provider: "openai", Label: "o4-mini", ContextWindow: 200_000, Vision: true, Reasoning: true},
		},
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
	Client       *http.Client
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
		Codec:        OpenAICodec{Dialect: dialect},
		HTTPClient:   cfg.Client,
		Models:       cfg.Models,
	})
}

// lookupKnownPresetModel looks up static metadata by bare model ID across all built-in
// official presets (used as a zero-network fallback for compat/gateway endpoints).
func lookupKnownPresetModel(modelID string) (runtime.ModelInfo, bool) {
	bare := strings.TrimSpace(modelID)
	if bare == "" {
		return runtime.ModelInfo{}, false
	}
	// Strip any leading "provider/" prefix (e.g. "deepseek/deepseek-flash" -> "deepseek-flash").
	if _, after, ok := strings.Cut(bare, "/"); ok && after != "" {
		bare = after
	}
	lower := strings.ToLower(bare)
	for _, m := range allBuiltinPresetModels() {
		if strings.ToLower(m.ID) == lower {
			return m, true
		}
	}
	return runtime.ModelInfo{}, false
}

func allBuiltinPresetModels() []runtime.ModelInfo {
	var out []runtime.ModelInfo
	for _, p := range []*HTTPProvider{
		NewDeepSeek(DeepSeekConfig{}),
		NewAnthropic(AnthropicConfig{}),
		NewOpenAI(OpenAIConfig{}),
		NewGemini(GeminiConfig{}),
		NewOpenCodeGo(OpenCodeGoConfig{}),
	} {
		out = append(out, p.PresetModels()...)
	}
	return out
}
