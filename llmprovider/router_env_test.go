package llmprovider

import (
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func clearProviderEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"DEEPSEEK_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"OPENCODE_API_KEY",
		"AXLE_COMPAT_BASE_URL",
		"AXLE_COMPAT_API_KEY",
		"AXLE_COMPAT_MODEL",
		"AXLE_MODEL",
	} {
		t.Setenv(key, "")
	}
}

func TestRouterConfigWithEnvFillsEmptyFields(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("DEEPSEEK_API_KEY", "sk-env")
	t.Setenv("AXLE_COMPAT_BASE_URL", "http://localhost:11434/v1")

	cfg := RouterConfig{
		DeepSeek: EndpointConfig{APIKey: "sk-explicit"},
	}.WithEnv()
	if cfg.DeepSeek.APIKey != "sk-explicit" {
		t.Fatalf("explicit key overwritten: %q", cfg.DeepSeek.APIKey)
	}
	if cfg.Compat.BaseURL != "http://localhost:11434/v1" {
		t.Fatalf("compat base url = %q", cfg.Compat.BaseURL)
	}
	if cfg.DefaultModel != "deepseek/deepseek-flash" {
		t.Fatalf("default model = %q", cfg.DefaultModel)
	}
	if !cfg.HasLLMProvider() {
		t.Fatal("expected HasProvider")
	}

	clearProviderEnv(t)
	empty := RouterConfig{}.WithEnv()
	if empty.HasLLMProvider() {
		t.Fatal("empty config should not report a provider")
	}
	if empty.DefaultModel != "" {
		t.Fatalf("empty default model = %q, want empty", empty.DefaultModel)
	}
}

func TestRouterConfigWithEnvOpenCodeGo(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("OPENCODE_API_KEY", "oc-secret")

	cfg := RouterConfig{}.WithEnv()
	if cfg.OpenCodeGo.APIKey != "oc-secret" {
		t.Fatalf("unexpected OpenCodeGo config: %+v", cfg.OpenCodeGo)
	}
	if !cfg.HasLLMProvider() {
		t.Fatal("expected HasProvider for opencode-go")
	}
	wantModel := "opencode-go/" + DefaultOpenCodeGoModel
	if cfg.DefaultModel != wantModel {
		t.Fatalf("default model = %q, want %q", cfg.DefaultModel, wantModel)
	}
	r := BuildRouter(cfg)
	p, model, err := r.Resolve(wantModel)
	if err != nil || p.ID() != "opencode-go" || model != DefaultOpenCodeGoModel {
		t.Fatalf("Resolve(%q) = p=%v model=%q err=%v", wantModel, p, model, err)
	}
}

func TestBuildRouterDefaultsToFirstRegisteredProviderAndSharesClient(t *testing.T) {
	r := BuildRouter(RouterConfig{
		Anthropic:  EndpointConfig{APIKey: "ant-key"},
		OpenCodeGo: EndpointConfig{APIKey: "oc-key"},
	})
	p, model, err := r.Resolve("claude-sonnet-4-5")
	if err != nil || p.ID() != "anthropic" || model != "claude-sonnet-4-5" {
		t.Fatalf("bare model should resolve to first registered provider (anthropic), got p=%v model=%q err=%v", p, model, err)
	}

	ant := r.providers["anthropic"].(*HTTPProvider)
	oc := r.providers["opencode-go"].(*HTTPProvider)
	if ant.cfg.HTTPClient == nil || ant.cfg.HTTPClient != oc.cfg.HTTPClient {
		t.Fatalf("expected providers built by BuildRouter to share one default http.Client")
	}
}

func TestRouterDefaultModelCompatEnvAndAuthError(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("AXLE_COMPAT_BASE_URL", "http://localhost:11434/v1")
	t.Setenv("AXLE_COMPAT_MODEL", "qwen2.5-coder:32b")

	cfg := RouterConfig{}.WithEnv()
	if cfg.DefaultModel != "compat/qwen2.5-coder:32b" {
		t.Fatalf("DefaultModel = %q, want compat/qwen2.5-coder:32b", cfg.DefaultModel)
	}
	r := BuildRouter(cfg)
	if r.DefaultModel() != "compat/qwen2.5-coder:32b" {
		t.Fatalf("Router.DefaultModel() = %q", r.DefaultModel())
	}
	p, model, err := r.Resolve("")
	if err != nil || p.ID() != "compat" || model != "qwen2.5-coder:32b" {
		t.Fatalf("Resolve(\"\") = p=%v model=%q err=%v", p, model, err)
	}

	// Missing built-in provider classifies as ErrKindAuth rather than ErrKindUnknown.
	if _, _, err := r.Resolve("anthropic/claude-sonnet-4-5"); func() bool { k, _ := runtime.ClassifyError(err); return k != runtime.ErrKindAuth }() {
		t.Fatalf("expected ErrKindAuth for unconfigured built-in provider, got %v", err)
	}

	// Empty router also classifies as ErrKindAuth.
	empty := BuildRouter(RouterConfig{})
	if _, _, err := empty.Resolve(""); func() bool { k, _ := runtime.ClassifyError(err); return k != runtime.ErrKindAuth }() {
		t.Fatalf("expected ErrKindAuth for empty router, got %v", err)
	}
}

func TestRouterLegacyGoogleProviderAlias(t *testing.T) {
	cfg := RouterConfig{
		Google: EndpointConfig{APIKey: "gem-key"},
	}
	if !cfg.HasLLMProvider() {
		t.Fatal("legacy Google endpoint should count as a configured provider")
	}
	if cfg.InferDefaultModel() != "gemini/gemini-2.5-pro" {
		t.Fatalf("InferDefaultModel = %q", cfg.InferDefaultModel())
	}
	r := BuildRouter(cfg)
	p, model, err := r.Resolve("google/gemini-2.5-flash")
	if err != nil || p.ID() != "gemini" || model != "gemini-2.5-flash" {
		t.Fatalf("Resolve(google/...) = p=%v model=%q err=%v", p, model, err)
	}
	ep, ok := cfg.Endpoint("google")
	if !ok || ep.APIKey != "gem-key" {
		t.Fatalf("Endpoint(google) = %+v, ok=%v", ep, ok)
	}
}
