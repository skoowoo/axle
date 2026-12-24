package provider

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// EndpointConfig holds API credentials and optional base URL for one LLM provider.
type EndpointConfig struct {
	APIKey  string
	BaseURL string
	Model   string // optional default model (used by OpenAI-compatible endpoints)
}

// RouterConfig is a pure-Go provider configuration (independent of CLI TOML files)
// used by BuildRouter and harness.Open.
type RouterConfig struct {
	DefaultModel string
	HTTPClient   *http.Client
	DeepSeek     EndpointConfig
	Anthropic    EndpointConfig
	OpenAI       EndpointConfig
	Google       EndpointConfig
	Compat       EndpointConfig
}

// WithEnv fills empty RouterConfig fields from standard provider environment
// variables. Explicit values already set on the config are left unchanged.
// This does not read ~/.config/axle.
func (c RouterConfig) WithEnv() RouterConfig {
	fill := func(dst *string, key string) {
		if strings.TrimSpace(*dst) == "" {
			if v := strings.TrimSpace(os.Getenv(key)); v != "" {
				*dst = v
			}
		}
	}
	fill(&c.DeepSeek.APIKey, "DEEPSEEK_API_KEY")
	fill(&c.DeepSeek.BaseURL, "DEEPSEEK_BASE_URL")
	fill(&c.Anthropic.APIKey, "ANTHROPIC_API_KEY")
	fill(&c.Anthropic.BaseURL, "ANTHROPIC_BASE_URL")
	fill(&c.OpenAI.APIKey, "OPENAI_API_KEY")
	fill(&c.OpenAI.BaseURL, "OPENAI_BASE_URL")
	fill(&c.Google.APIKey, "GEMINI_API_KEY")
	fill(&c.Compat.BaseURL, "AXLE_COMPAT_BASE_URL")
	fill(&c.Compat.APIKey, "AXLE_COMPAT_API_KEY")
	fill(&c.DefaultModel, "AXLE_MODEL")
	if strings.TrimSpace(c.DefaultModel) == "" {
		switch {
		case c.DeepSeek.APIKey != "":
			c.DefaultModel = "deepseek/deepseek-flash"
		case c.Anthropic.APIKey != "":
			c.DefaultModel = "anthropic/claude-sonnet-4-5"
		case c.OpenAI.APIKey != "":
			c.DefaultModel = "openai/gpt-5"
		case c.Google.APIKey != "":
			c.DefaultModel = "google/gemini-2.5-pro"
		case c.Compat.BaseURL != "":
			m := c.Compat.Model
			if m == "" {
				m = "default"
			}
			c.DefaultModel = "compat/" + m
		}
	}
	return c
}

// HasProvider reports whether at least one model provider is configured.
func (c RouterConfig) HasProvider() bool {
	return c.DeepSeek.APIKey != "" ||
		c.Anthropic.APIKey != "" ||
		c.OpenAI.APIKey != "" ||
		c.Google.APIKey != "" ||
		c.Compat.BaseURL != ""
}

// BuildRouter constructs a Router with all providers that have credentials/endpoints set.
func BuildRouter(cfg RouterConfig) *Router {
	defaultProv, _, _ := strings.Cut(cfg.DefaultModel, "/")
	if defaultProv == "" {
		defaultProv = "deepseek"
	}
	r := NewRouter(defaultProv)
	if cfg.DeepSeek.APIKey != "" {
		r.Register(NewDeepSeek(DeepSeekConfig{
			APIKey:  cfg.DeepSeek.APIKey,
			BaseURL: cfg.DeepSeek.BaseURL,
			Client:  cfg.HTTPClient,
		}))
	}
	if cfg.Anthropic.APIKey != "" {
		r.Register(NewAnthropic(AnthropicConfig{
			APIKey:  cfg.Anthropic.APIKey,
			BaseURL: cfg.Anthropic.BaseURL,
			Client:  cfg.HTTPClient,
		}))
	}
	if cfg.OpenAI.APIKey != "" {
		r.Register(NewOpenAI(OpenAIConfig{
			ProviderID: "openai",
			APIKey:     cfg.OpenAI.APIKey,
			BaseURL:    cfg.OpenAI.BaseURL,
			Client:     cfg.HTTPClient,
		}))
	}
	if cfg.Google.APIKey != "" {
		r.Register(NewGemini(GeminiConfig{
			APIKey:  cfg.Google.APIKey,
			BaseURL: cfg.Google.BaseURL,
			Client:  cfg.HTTPClient,
		}))
	}
	if cfg.Compat.BaseURL != "" {
		r.Register(NewOpenAI(OpenAIConfig{
			ProviderID:   "compat",
			APIKey:       cfg.Compat.APIKey,
			BaseURL:      cfg.Compat.BaseURL,
			DefaultModel: cfg.Compat.Model,
			Client:       cfg.HTTPClient,
		}))
	}
	return r
}

// Router dispatches "provider/model" (and optional aliases) to registered providers.
type Router struct {
	mu              sync.RWMutex
	providers       map[string]runtime.Provider
	aliases         map[string]string
	defaultProvider string
}

func NewRouter(defaultProvider string, providers ...runtime.Provider) *Router {
	r := &Router{
		providers:       make(map[string]runtime.Provider, len(providers)),
		aliases:         map[string]string{},
		defaultProvider: defaultProvider,
	}
	for _, p := range providers {
		if p != nil {
			r.providers[p.ID()] = p
		}
	}
	return r
}

func (r *Router) Register(p runtime.Provider) {
	if p == nil {
		return
	}
	r.mu.Lock()
	r.providers[p.ID()] = p
	r.mu.Unlock()
}

func (r *Router) Alias(alias, target string) {
	r.mu.Lock()
	r.aliases[alias] = target
	r.mu.Unlock()
}

func (r *Router) ID() string { return "router" }

func (r *Router) Resolve(spec string) (runtime.Provider, string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if target, ok := r.aliases[spec]; ok {
		spec = target
	}
	provID, modelID, ok := strings.Cut(spec, "/")
	if !ok {
		provID = r.defaultProvider
		modelID = spec
	}
	p, exists := r.providers[provID]
	if !exists {
		return nil, "", fmt.Errorf("axle: unknown provider %q (model %q)", provID, spec)
	}
	return p, modelID, nil
}

func (r *Router) Stream(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p, modelID, err := r.Resolve(req.Model)
	if err != nil {
		return nil, err
	}
	req.Model = modelID
	return p.Stream(ctx, req)
}

func (r *Router) ListModels(ctx context.Context) ([]runtime.ModelInfo, error) {
	r.mu.RLock()
	ids := make([]string, 0, len(r.providers))
	provs := make(map[string]runtime.Provider, len(r.providers))
	for id, p := range r.providers {
		ids = append(ids, id)
		provs[id] = p
	}
	r.mu.RUnlock()

	sort.Strings(ids)
	results := make([][]runtime.ModelInfo, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(idx int, provID string, p runtime.Provider) {
			defer wg.Done()
			list, err := p.ListModels(ctx)
			if err != nil {
				return
			}
			for j := range list {
				if !strings.Contains(list[j].ID, "/") {
					list[j].ID = provID + "/" + list[j].ID
				}
				list[j].Provider = provID
			}
			results[idx] = list
		}(i, id, provs[id])
	}
	wg.Wait()

	var out []runtime.ModelInfo
	for _, list := range results {
		out = append(out, list...)
	}
	return out, nil
}

// LookupPresetModel resolves static model metadata without making any network requests.
func (r *Router) LookupPresetModel(spec string) (runtime.ModelInfo, bool) {
	p, modelID, err := r.Resolve(spec)
	if err != nil {
		return runtime.ModelInfo{}, false
	}
	type presetLister interface {
		PresetModels() []runtime.ModelInfo
	}
	pl, ok := p.(presetLister)
	if !ok {
		return runtime.ModelInfo{}, false
	}
	provID := p.ID()
	for _, m := range pl.PresetModels() {
		id := m.ID
		if !strings.Contains(id, "/") {
			id = provID + "/" + id
		}
		if m.ID == modelID || id == spec || id == provID+"/"+modelID {
			m.ID = id
			m.Provider = provID
			return m, true
		}
	}
	return runtime.ModelInfo{}, false
}

func (r *Router) LookupModel(ctx context.Context, spec string) (runtime.ModelInfo, bool) {
	if info, ok := r.LookupPresetModel(spec); ok && info.ContextWindow > 0 {
		return info, true
	}
	models, err := r.ListModels(ctx)
	if err != nil {
		return runtime.ModelInfo{}, false
	}
	for _, m := range models {
		if m.ID == spec {
			return m, true
		}
	}
	return runtime.ModelInfo{}, false
}
