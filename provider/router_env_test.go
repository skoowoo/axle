package provider

import "testing"

func TestRouterConfigWithEnvFillsEmptyFields(t *testing.T) {
	for _, key := range []string{
		"DEEPSEEK_API_KEY", "DEEPSEEK_BASE_URL",
		"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
		"OPENAI_API_KEY", "OPENAI_BASE_URL",
		"GEMINI_API_KEY",
		"AXLE_COMPAT_BASE_URL", "AXLE_COMPAT_API_KEY",
		"AXLE_MODEL",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("DEEPSEEK_API_KEY", "sk-env")
	t.Setenv("DEEPSEEK_BASE_URL", "https://example.test")

	cfg := RouterConfig{
		DeepSeek: EndpointConfig{APIKey: "sk-explicit"},
	}.WithEnv()
	if cfg.DeepSeek.APIKey != "sk-explicit" {
		t.Fatalf("explicit key overwritten: %q", cfg.DeepSeek.APIKey)
	}
	if cfg.DeepSeek.BaseURL != "https://example.test" {
		t.Fatalf("base url = %q", cfg.DeepSeek.BaseURL)
	}
	if cfg.DefaultModel != "deepseek/deepseek-flash" {
		t.Fatalf("default model = %q", cfg.DefaultModel)
	}
	if !cfg.HasProvider() {
		t.Fatal("expected HasProvider")
	}

	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("DEEPSEEK_BASE_URL", "")
	empty := RouterConfig{}.WithEnv()
	if empty.HasProvider() {
		t.Fatal("empty config should not report a provider")
	}
}
