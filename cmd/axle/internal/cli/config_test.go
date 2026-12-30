package cli

import (
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/mcpclient"
)

func TestSaveDefaultModelPreservesExistingConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	initial := "[deepseek]\napi_key = \"sk-keep\"\n"
	if err := os.WriteFile(p, []byte(initial), 0o600); err != nil {
		t.Fatalf("write initial: %v", err)
	}
	if err := axlecfg.SaveDefaultModelAt(p, "deepseek/deepseek-flash"); err != nil {
		t.Fatalf("saveDefaultModelAt: %v", err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	text := string(got)
	if !strings.Contains(text, `default_model = 'deepseek/deepseek-flash'`) &&
		!strings.Contains(text, `default_model = "deepseek/deepseek-flash"`) {
		t.Fatalf("expected persisted default_model, got:\n%s", text)
	}
	if !strings.Contains(text, "sk-keep") {
		t.Fatalf("expected existing api_key preserved, got:\n%s", text)
	}
}

func TestLoadConfigDefaultsDeepSeekFlash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DEEPSEEK_API_KEY", "k")
	t.Setenv("AXLE_MODEL", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("AXLE_COMPAT_BASE_URL", "")
	cfg := axlecfg.Load()
	if cfg.DefaultModel != "deepseek/deepseek-flash" {
		t.Fatalf("default model = %q, want deepseek/deepseek-flash", cfg.DefaultModel)
	}
}

func TestSaveAndRemoveMCPServer(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := axlecfg.SaveDefaultModelAt(p, "deepseek/deepseek-flash"); err != nil {
		t.Fatal(err)
	}
	if err := axlecfg.SaveMCPServerAt(p, mcpclient.ServerConfig{
		Name: "docs",
		Type: "http",
		URL:  "https://mcp.example.com",
	}); err != nil {
		t.Fatalf("saveMCPServerAt: %v", err)
	}
	if err := axlecfg.SaveMCPServerAt(p, mcpclient.ServerConfig{
		Name:    "fs",
		Type:    "stdio",
		Command: "npx",
		Args:    []string{"-y", "@modelcontextprotocol/server-filesystem", "."},
	}); err != nil {
		t.Fatalf("saveMCPServerAt stdio: %v", err)
	}

	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "https://mcp.example.com") || !strings.Contains(text, "deepseek/deepseek-flash") {
		t.Fatalf("unexpected config.toml:\n%s", text)
	}

	removed, err := axlecfg.RemoveMCPServerAt(p, "docs")
	if err != nil || !removed {
		t.Fatalf("removeMCPServerAt = %v, %v", removed, err)
	}
	removedAgain, err := axlecfg.RemoveMCPServerAt(p, "docs")
	if err != nil || removedAgain {
		t.Fatalf("second remove = %v, %v", removedAgain, err)
	}
}

func TestMergeMCPServersPrecedence(t *testing.T) {
	base := map[string]axlecfg.MCPServerConfig{
		"b": {Type: "http", URL: "https://b.old"},
		"a": {Type: "stdio", Command: "cmd-a"},
	}
	overrides := []mcpclient.ServerConfig{
		{Name: "b", Type: "http", URL: "https://b.new"},
		{Name: "c", Type: "http", URL: "https://c.new"},
	}
	merged := axlecfg.MergeMCPServers(base, overrides)
	if len(merged) != 3 {
		t.Fatalf("len = %d, want 3", len(merged))
	}
	if merged[0].Name != "a" || merged[1].Name != "b" || merged[1].URL != "https://b.new" || merged[2].Name != "c" {
		t.Fatalf("unexpected merged order/values: %+v", merged)
	}
}

func TestMaskKey(t *testing.T) {
	if got := maskKey("short"); got != "****" {
		t.Fatalf("maskKey(short) = %q", got)
	}
	if got := maskKey("sk-1234567890abcdef"); got != "sk-1…cdef" {
		t.Fatalf("maskKey(long) = %q", got)
	}
}

func TestSaveProviderPreservesExistingEntries(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := axlecfg.SaveMCPServerAt(p, mcpclient.ServerConfig{
		Name: "notes",
		Type: "http",
		URL:  "https://mcp.notes.local",
	}); err != nil {
		t.Fatal(err)
	}

	if err := axlecfg.SaveProviderAt(p, axlecfg.ProviderSetup{
		ProviderID:   "deepseek",
		APIKey:       "sk-new-key",
		DefaultModel: "deepseek/deepseek-flash",
	}); err != nil {
		t.Fatalf("SaveProviderAt deepseek: %v", err)
	}
	if err := axlecfg.SaveProviderAt(p, axlecfg.ProviderSetup{
		ProviderID:   "compat",
		BaseURL:      "http://localhost:11434/v1",
		Model:        "llama3.2",
		DefaultModel: "compat/llama3.2",
	}); err != nil {
		t.Fatalf("SaveProviderAt compat: %v", err)
	}

	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"sk-new-key", "http://localhost:11434/v1", "llama3.2", "compat/llama3.2", "https://mcp.notes.local"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q preserved in config.toml:\n%s", want, text)
		}
	}
}

func TestSetupRequiresInteractiveTTY(t *testing.T) {
	cmd := NewRootCmd()
	cmd.SetArgs([]string{"setup"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected axle setup without TTY to return usage error")
	}
	if !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSuggestUnknownSubcommand(t *testing.T) {
	root := NewRootCmd()
	cases := map[string]string{
		"init":     "`axle setup`",
		"setp":     "`axle setup`",
		"modles":   "`axle models`",
		"model":    "`axle models`",
		"version":  "`axle --version`",
		"sessinos": "`axle sessions`",
	}
	for arg, want := range cases {
		got, ok := suggestUnknownSubcommand(root, arg)
		if !ok || got != want {
			t.Fatalf("suggestUnknownSubcommand(%q) = (%q, %v), want (%q, true)", arg, got, ok, want)
		}
	}
	for _, prompt := range []string{"hello", "Summarize this folder", "hi!"} {
		if got, ok := suggestUnknownSubcommand(root, prompt); ok {
			t.Fatalf("did not expect subcommand suggestion for normal prompt %q, got %q", prompt, got)
		}
	}
}
