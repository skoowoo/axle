package llmprovider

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

// EndpointConfig holds API credentials and optional overrides for one LLM provider.
// BaseURL and Model are primarily used by Compat (or programmatically by Go SDK callers).
type EndpointConfig struct {
	APIKey  string
	BaseURL string
	Model   string
}

// BuiltinProvider describes one built-in LLM provider registered by BuildRouter.
type BuiltinProvider struct {
	ID           string
	Label        string // human-friendly display name (e.g. "Google Gemini")
	APIKeyEnv    string
	BaseURLEnv   string // non-empty only for providers that require a user-configured base URL (compat)
	ModelEnv     string // optional env var for overriding default model on compat endpoints
	DefaultModel string // bare model ID without "provider/" prefix
	NeedsBaseURL bool
}

type builtinSpec struct {
	BuiltinProvider
	endpoint func(*RouterConfig) *EndpointConfig
	build    func(ep EndpointConfig, client *http.Client, ua string) runtime.LLMProvider
}

var builtinSpecs = []builtinSpec{
	{
		BuiltinProvider: BuiltinProvider{
			ID:           "deepseek",
			Label:        "DeepSeek",
			APIKeyEnv:    "DEEPSEEK_API_KEY",
			DefaultModel: "deepseek-flash",
		},
		endpoint: func(c *RouterConfig) *EndpointConfig { return &c.DeepSeek },
		build: func(ep EndpointConfig, client *http.Client, _ string) runtime.LLMProvider {
			return NewDeepSeek(DeepSeekConfig{APIKey: ep.APIKey, BaseURL: ep.BaseURL, HTTPClient: client})
		},
	},
	{
		BuiltinProvider: BuiltinProvider{
			ID:           "anthropic",
			Label:        "Anthropic",
			APIKeyEnv:    "ANTHROPIC_API_KEY",
			DefaultModel: "claude-sonnet-4-5",
		},
		endpoint: func(c *RouterConfig) *EndpointConfig { return &c.Anthropic },
		build: func(ep EndpointConfig, client *http.Client, _ string) runtime.LLMProvider {
			return NewAnthropic(AnthropicConfig{APIKey: ep.APIKey, BaseURL: ep.BaseURL, HTTPClient: client})
		},
	},
	{
		BuiltinProvider: BuiltinProvider{
			ID:           "openai",
			Label:        "OpenAI",
			APIKeyEnv:    "OPENAI_API_KEY",
			DefaultModel: "gpt-5",
		},
		endpoint: func(c *RouterConfig) *EndpointConfig { return &c.OpenAI },
		build: func(ep EndpointConfig, client *http.Client, _ string) runtime.LLMProvider {
			return NewOpenAI(OpenAIConfig{APIKey: ep.APIKey, BaseURL: ep.BaseURL, HTTPClient: client})
		},
	},
	{
		BuiltinProvider: BuiltinProvider{
			ID:           "gemini",
			Label:        "Google Gemini",
			APIKeyEnv:    "GEMINI_API_KEY",
			DefaultModel: "gemini-2.5-pro",
		},
		endpoint: func(c *RouterConfig) *EndpointConfig { return &c.Gemini },
		build: func(ep EndpointConfig, client *http.Client, _ string) runtime.LLMProvider {
			return NewGemini(GeminiConfig{APIKey: ep.APIKey, BaseURL: ep.BaseURL, HTTPClient: client})
		},
	},
	{
		BuiltinProvider: BuiltinProvider{
			ID:           "opencode-go",
			Label:        "OpenCode Go",
			APIKeyEnv:    "OPENCODE_API_KEY",
			DefaultModel: DefaultOpenCodeGoModel,
		},
		endpoint: func(c *RouterConfig) *EndpointConfig { return &c.OpenCodeGo },
		build: func(ep EndpointConfig, client *http.Client, ua string) runtime.LLMProvider {
			return NewOpenCodeGo(OpenCodeGoConfig{APIKey: ep.APIKey, BaseURL: ep.BaseURL, UserAgent: ua, HTTPClient: client})
		},
	},
	{
		BuiltinProvider: BuiltinProvider{
			ID:           "compat",
			Label:        "OpenAI-Compatible",
			APIKeyEnv:    "AXLE_COMPAT_API_KEY",
			BaseURLEnv:   "AXLE_COMPAT_BASE_URL",
			ModelEnv:     "AXLE_COMPAT_MODEL",
			DefaultModel: "default",
			NeedsBaseURL: true,
		},
		endpoint: func(c *RouterConfig) *EndpointConfig { return &c.Compat },
		build: func(ep EndpointConfig, client *http.Client, _ string) runtime.LLMProvider {
			return NewOpenAICompat(OpenAICompatConfig{
				ProviderID:   "compat",
				APIKey:       ep.APIKey,
				BaseURL:      ep.BaseURL,
				DefaultModel: ep.Model,
				HTTPClient:   client,
			})
		},
	},
}

func (s builtinSpec) configured(ep EndpointConfig) bool {
	if s.NeedsBaseURL {
		return strings.TrimSpace(ep.BaseURL) != ""
	}
	return strings.TrimSpace(ep.APIKey) != ""
}

func (s builtinSpec) defaultModel(ep EndpointConfig) string {
	m := strings.TrimSpace(ep.Model)
	if m == "" {
		m = s.DefaultModel
	}
	return s.ID + "/" + m
}

// BuiltinProviders returns metadata for all built-in providers in default precedence order.
func BuiltinProviders() []BuiltinProvider {
	out := make([]BuiltinProvider, len(builtinSpecs))
	for i, s := range builtinSpecs {
		out[i] = s.BuiltinProvider
	}
	return out
}

// APIKeyEnvNames returns the standard API key environment variable names for official built-in providers.
func APIKeyEnvNames() []string {
	out := make([]string, 0, len(builtinSpecs))
	for _, s := range builtinSpecs {
		if !s.NeedsBaseURL && s.APIKeyEnv != "" {
			out = append(out, s.APIKeyEnv)
		}
	}
	return out
}

// RouterConfig is a pure-Go provider configuration (independent of CLI TOML files)
// used by BuildRouter and axle.Open.
type RouterConfig struct {
	DefaultModel string
	UserAgent    string
	HTTPClient   *http.Client
	DeepSeek     EndpointConfig
	Anthropic    EndpointConfig
	OpenAI       EndpointConfig
	Gemini       EndpointConfig
	Google       EndpointConfig // legacy alias for Gemini
	OpenCodeGo   EndpointConfig
	Compat       EndpointConfig
}

// Endpoint returns the EndpointConfig for a built-in provider ID.
func (c RouterConfig) Endpoint(id string) (EndpointConfig, bool) {
	c = c.withLegacyGemini()
	id = canonicalProviderID(id)
	for _, s := range builtinSpecs {
		if s.ID == id {
			return *s.endpoint(&c), true
		}
	}
	return EndpointConfig{}, false
}

// Merge overlays non-empty fields from src onto c and returns the merged config.
func (c RouterConfig) Merge(src RouterConfig) RouterConfig {
	c = c.withLegacyGemini()
	src = src.withLegacyGemini()
	if strings.TrimSpace(src.DefaultModel) != "" {
		c.DefaultModel = src.DefaultModel
	}
	if strings.TrimSpace(src.UserAgent) != "" {
		c.UserAgent = src.UserAgent
	}
	if src.HTTPClient != nil {
		c.HTTPClient = src.HTTPClient
	}
	for _, s := range builtinSpecs {
		dstEp := s.endpoint(&c)
		srcEp := s.endpoint(&src)
		if srcEp.APIKey != "" {
			dstEp.APIKey = srcEp.APIKey
		}
		if srcEp.BaseURL != "" {
			dstEp.BaseURL = srcEp.BaseURL
		}
		if srcEp.Model != "" {
			dstEp.Model = srcEp.Model
		}
	}
	return c
}

// WithEnv fills empty RouterConfig fields from standard provider environment
// variables. Explicit values already set on the config are left unchanged.
// This does not read ~/.config/axle.
func (c RouterConfig) WithEnv() RouterConfig {
	return c.applyEnv(os.Getenv, false)
}

// OverlayEnv overlays non-empty standard provider environment variables on top of c
// (used by CLI config loading where environment variables override config.toml).
func (c RouterConfig) OverlayEnv(lookup func(string) string) RouterConfig {
	if lookup == nil {
		lookup = os.Getenv
	}
	return c.applyEnv(lookup, true)
}

func (c RouterConfig) applyEnv(lookup func(string) string, overwrite bool) RouterConfig {
	c = c.withLegacyGemini()
	apply := func(dst *string, key string) {
		if key == "" {
			return
		}
		if !overwrite && strings.TrimSpace(*dst) != "" {
			return
		}
		if v := strings.TrimSpace(lookup(key)); v != "" {
			*dst = v
		}
	}
	for _, s := range builtinSpecs {
		ep := s.endpoint(&c)
		apply(&ep.APIKey, s.APIKeyEnv)
		apply(&ep.BaseURL, s.BaseURLEnv)
		apply(&ep.Model, s.ModelEnv)
	}
	apply(&c.DefaultModel, "AXLE_MODEL")
	if strings.TrimSpace(c.DefaultModel) == "" {
		c.DefaultModel = c.InferDefaultModel()
	}
	return c
}

// InferDefaultModel returns DefaultModel when set, or the default model for the
// highest-precedence configured built-in LLM provider.
func (c RouterConfig) InferDefaultModel() string {
	c = c.withLegacyGemini()
	if dm := strings.TrimSpace(c.DefaultModel); dm != "" {
		return dm
	}
	for _, s := range builtinSpecs {
		ep := *s.endpoint(&c)
		if s.configured(ep) {
			return s.defaultModel(ep)
		}
	}
	return ""
}

// HasLLMProvider reports whether at least one LLM provider is configured.
func (c RouterConfig) HasLLMProvider() bool {
	c = c.withLegacyGemini()
	for _, s := range builtinSpecs {
		if s.configured(*s.endpoint(&c)) {
			return true
		}
	}
	return false
}

// BuildRouter constructs a Router with all providers that have credentials/endpoints set.
func BuildRouter(cfg RouterConfig) *Router {
	r := &Router{
		providers:  make(map[string]runtime.LLMProvider),
		aliases:    map[string]string{},
		httpClient: cfg.HTTPClient,
	}
	r.Reload(cfg)
	return r
}

func canonicalProviderID(id string) string {
	if id == "google" {
		return "gemini"
	}
	return id
}

func (c RouterConfig) withLegacyGemini() RouterConfig {
	if strings.TrimSpace(c.Gemini.APIKey) == "" {
		c.Gemini.APIKey = c.Google.APIKey
	}
	if strings.TrimSpace(c.Gemini.BaseURL) == "" {
		c.Gemini.BaseURL = c.Google.BaseURL
	}
	if strings.TrimSpace(c.Gemini.Model) == "" {
		c.Gemini.Model = c.Google.Model
	}
	return c
}

// Router dispatches "llm/model" (and optional aliases) to registered LLM providers.
// It is safe for concurrent use and supports hot-reloading credentials via Reload
// while preserving its underlying HTTP connection pool and aliases.
type Router struct {
	mu              sync.RWMutex
	providers       map[string]runtime.LLMProvider
	aliases         map[string]string
	defaultProvider string
	defaultModel    string
	httpClient      *http.Client
}

func NewRouter(defaultProvider string, providers ...runtime.LLMProvider) *Router {
	r := &Router{
		providers:       make(map[string]runtime.LLMProvider, len(providers)),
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

// Reload atomically replaces the router's built-in provider instances from cfg
// (preserving the shared *http.Client connection pool unless cfg.HTTPClient is set,
// as well as existing aliases and non-builtin custom providers).
func (r *Router) Reload(cfg RouterConfig) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	sharedClient := cfg.HTTPClient
	if sharedClient == nil {
		sharedClient = r.httpClient
	}
	if sharedClient == nil {
		sharedClient = defaultHTTPClient()
	}
	r.httpClient = sharedClient
	cfg = cfg.withLegacyGemini()

	builtinIDs := make(map[string]struct{}, len(builtinSpecs))
	for _, s := range builtinSpecs {
		builtinIDs[s.ID] = struct{}{}
	}
	next := make(map[string]runtime.LLMProvider, len(builtinSpecs))
	for id, p := range r.providers {
		if _, isBuiltin := builtinIDs[id]; !isBuiltin {
			next[id] = p
		}
	}

	var firstRegistered string
	for _, s := range builtinSpecs {
		ep := *s.endpoint(&cfg)
		if s.configured(ep) {
			p := s.build(ep, sharedClient, cfg.UserAgent)
			next[p.ID()] = p
			if firstRegistered == "" {
				firstRegistered = p.ID()
			}
		}
	}

	defaultProv := ""
	if p, _, ok := strings.Cut(strings.TrimSpace(cfg.DefaultModel), "/"); ok && p != "" {
		defaultProv = canonicalProviderID(p)
	}
	if defaultProv == "" && firstRegistered != "" {
		defaultProv = firstRegistered
	}
	if defaultProv == "" {
		defaultProv = "deepseek"
	}

	r.providers = next
	r.defaultProvider = defaultProv
	r.defaultModel = cfg.InferDefaultModel()
}

// DefaultModel returns the router's inferred or configured default model spec
// (e.g. "deepseek/deepseek-flash"), or empty if no provider is configured.
func (r *Router) DefaultModel() string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.defaultModel
}

func (r *Router) Register(p runtime.LLMProvider) {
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

// ResolveLLMProviderID returns the underlying provider ID that handles spec
// (resolving aliases and default models so thinking-signature attribution stays
// accurate even for bare or aliased model names).
func (r *Router) ResolveLLMProviderID(spec string) string {
	p, _, err := r.Resolve(spec)
	if err != nil || p == nil {
		return ""
	}
	return p.ID()
}

func (r *Router) Resolve(spec string) (runtime.LLMProvider, string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	spec = strings.TrimSpace(spec)
	if target, ok := r.aliases[spec]; ok {
		spec = target
	}
	if (spec == "" || spec == "default") && r.defaultModel != "" {
		spec = r.defaultModel
		if target, ok := r.aliases[spec]; ok {
			spec = target
		}
	}
	provID, modelID, ok := strings.Cut(spec, "/")
	if !ok {
		provID = r.defaultProvider
		modelID = spec
	}
	provID = canonicalProviderID(provID)
	p, exists := r.providers[provID]
	if !exists {
		if len(r.providers) == 0 {
			return nil, "", &APIError{
				Provider: provID,
				Kind:     ErrKindAuth,
				Message:  "no LLM provider configured (missing API key or base URL)",
			}
		}
		for _, s := range builtinSpecs {
			if s.ID == provID {
				return nil, "", &APIError{
					Provider: provID,
					Kind:     ErrKindAuth,
					Message:  fmt.Sprintf("provider %q is not configured (missing API key or base URL)", provID),
				}
			}
		}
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

// ModelLister is an optional LLMProvider extension implemented by providers
// that can enumerate models for Router.ListModels and Router.ListModelsReport.
type ModelLister interface {
	ListModels(ctx context.Context) ([]runtime.ModelInfo, error)
}

func (r *Router) ListModels(ctx context.Context) ([]runtime.ModelInfo, error) {
	models, _ := r.ListModelsReport(ctx)
	return models, nil
}

type modelFetcher interface {
	FetchModels(ctx context.Context) ([]runtime.ModelInfo, error)
}

type presetLister interface {
	PresetModels() []runtime.ModelInfo
}

// ListModelsReport queries all registered providers concurrently, returning the
// combined model list (falling back to static presets per provider on failure)
// alongside any per-provider fetch errors for diagnostics.
func (r *Router) ListModelsReport(ctx context.Context) ([]runtime.ModelInfo, map[string]error) {
	r.mu.RLock()
	ids := make([]string, 0, len(r.providers))
	provs := make(map[string]runtime.LLMProvider, len(r.providers))
	for id, p := range r.providers {
		ids = append(ids, id)
		provs[id] = p
	}
	r.mu.RUnlock()

	sort.Strings(ids)
	results := make([][]runtime.ModelInfo, len(ids))
	fetchErrs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(idx int, provID string, p runtime.LLMProvider) {
			defer wg.Done()
			var list []runtime.ModelInfo
			var err error
			if fetcher, ok := p.(modelFetcher); ok {
				list, err = fetcher.FetchModels(ctx)
				if err != nil {
					fetchErrs[idx] = err
					if pl, ok := p.(presetLister); ok {
						list = pl.PresetModels()
					}
				}
			} else if lister, ok := p.(ModelLister); ok {
				list, err = lister.ListModels(ctx)
				if err != nil {
					fetchErrs[idx] = err
					return
				}
			}
			for j := range list {
				if !strings.HasPrefix(list[j].ID, provID+"/") {
					list[j].ID = provID + "/" + list[j].ID
				}
				list[j].Provider = provID
			}
			results[idx] = list
		}(i, id, provs[id])
	}
	wg.Wait()

	var out []runtime.ModelInfo
	var errs map[string]error
	for i, list := range results {
		out = append(out, list...)
		if fetchErrs[i] != nil {
			if errs == nil {
				errs = make(map[string]error)
			}
			errs[ids[i]] = fetchErrs[i]
		}
	}
	return out, errs
}

// LookupPresetModel resolves static model metadata without making any network requests.
// If the target provider has no explicit preset for the model (e.g. a compat gateway serving
// "deepseek-flash"), it falls back to known built-in presets matched by bare model ID.
func (r *Router) LookupPresetModel(spec string) (runtime.ModelInfo, bool) {
	p, modelID, err := r.Resolve(spec)
	if err == nil {
		provID := p.ID()
		if pl, ok := p.(presetLister); ok {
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
		}
		if m, ok := lookupKnownPresetModel(modelID); ok {
			m.ID = provID + "/" + modelID
			m.Provider = provID
			return m, true
		}
		return runtime.ModelInfo{}, false
	}
	// Provider not registered in this Router; still allow static metadata lookup by bare ID.
	if m, ok := lookupKnownPresetModel(spec); ok {
		if prov, bare, hasSlash := strings.Cut(strings.TrimSpace(spec), "/"); hasSlash && prov != "" && bare != "" {
			prov = canonicalProviderID(prov)
			m.Provider = prov
			m.ID = prov + "/" + bare
		}
		return m, true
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
