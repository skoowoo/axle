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
	base := map[string]mcpclient.ServerConfig{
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
