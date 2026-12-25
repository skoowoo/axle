package provider

import "testing"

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
	if !cfg.HasProvider() {
		t.Fatal("expected HasProvider")
	}

	clearProviderEnv(t)
	empty := RouterConfig{}.WithEnv()
	if empty.HasProvider() {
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
	if !cfg.HasProvider() {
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
	if ant.spec.HTTPClient == nil || ant.spec.HTTPClient != oc.spec.HTTPClient {
		t.Fatalf("expected providers built by BuildRouter to share one default http.Client")
	}
}
