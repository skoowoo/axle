package provider

import (
	"net/http"

	"github.com/skoowoo/axle/runtime"
)

type DeepSeekConfig struct {
	APIKey  string
	BaseURL string
	Client  *http.Client
}

// NewDeepSeek creates a DeepSeek official API provider.
func NewDeepSeek(cfg DeepSeekConfig) *HTTPProvider {
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.deepseek.com"
	}
	return NewHTTPProvider(Spec{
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

type OpenAIConfig struct {
	ProviderID   string // defaults to "openai"
	APIKey       string
	BaseURL      string // defaults to "https://api.openai.com/v1"
	DefaultModel string
	Dialect      *OpenAIDialect
	Client       *http.Client
	Models       []runtime.ModelInfo
}

func NewOpenAI(cfg OpenAIConfig) *HTTPProvider {
	id := cfg.ProviderID
	if id == "" {
		id = "openai"
	}
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	dm := cfg.DefaultModel
	if dm == "" {
		dm = "gpt-5"
	}
	dialect := DialectOpenAI
	if cfg.Dialect != nil {
		dialect = *cfg.Dialect
	} else if id != "openai" {
		dialect = DialectCompat
	}
	auth := BearerAuth(id, cfg.APIKey)
	if id != "openai" {
		auth = OptionalBearerAuth(cfg.APIKey)
	}
	models := cfg.Models
	if len(models) == 0 && id == "openai" {
		models = []runtime.ModelInfo{
			{ID: "gpt-5", Provider: "openai", Label: "GPT-5", ContextWindow: 200_000, Vision: true, Reasoning: true},
			{ID: "gpt-5-mini", Provider: "openai", Label: "GPT-5 Mini", ContextWindow: 200_000, Vision: true, Reasoning: true},
			{ID: "o4-mini", Provider: "openai", Label: "o4-mini", ContextWindow: 200_000, Vision: true, Reasoning: true},
		}
	}
	return NewHTTPProvider(Spec{
		ID:           id,
		BaseURL:      base,
		DefaultModel: dm,
		Auth:         auth,
		Codec:        OpenAICodec{Dialect: dialect},
		HTTPClient:   cfg.Client,
		Models:       models,
	})
}
