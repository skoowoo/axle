package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
)

func TestSaveMCPServerPersistsAllFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	err := axlecfg.SaveMCPServerAt(p, mcpclient.ServerConfig{
		Name:                "docs",
		Type:                "auto",
		URL:                 "https://mcp.example.com",
		Headers:             map[string]string{"Authorization": "Bearer tok"},
		AllowTools:          []string{"search*"},
		DenyTools:           []string{"delete*"},
		EnableNotifications: true,
		TimeoutSeconds:      45,
	})
	if err != nil {
		t.Fatalf("saveMCPServerAt: %v", err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"allow_tools", "search*", "deny_tools", "delete*", "enable_notifications", "timeout_seconds", "45"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in saved config.toml:\n%s", want, text)
		}
	}
}

func TestTruncateInlineIsUTF8SafeAndHeadlessMCPSummary(t *testing.T) {
	cjk := "这是一个很长的中文工具描述用于测试不会把汉字截断成乱码"
	got := truncateInline(cjk, 12)
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("invalid truncated UTF-8 string: %q", got)
	}
	if !permission.IsReadOnlyToolCall("mcp_list_resources", nil) || !permission.IsReadOnlyToolCall("mcp_read_resource", nil) {
		t.Fatal("expected MCP resource/prompt helper tools to be read-only")
	}
	if sum := tui.FormatToolSummary("docs__search", []byte(`{"query":"mcp spec","limit":5}`), "/repo"); !strings.Contains(sum, `query="mcp spec"`) || !strings.Contains(sum, `limit=5`) {
		t.Fatalf("unexpected headless MCP summary: %q", sum)
	}
	if sum := tui.FormatToolSummary("mcp_read_resource", []byte(`{"server":"docs","uri":"doc://guide"}`), "/repo"); sum != "docs doc://guide" {
		t.Fatalf("unexpected mcp_read_resource summary: %q", sum)
	}

	var buf bytes.Buffer
	renderMCPStatuses(&buf, []mcpclient.ServerStatus{
		{Name: "docs", Transport: "http", Connected: true, ToolCount: 4, HasResources: true, LatencyMs: 85},
		{Name: "broken", Transport: "stdio", Connected: false, Error: "connection refused"},
	}, false)
	out := buf.String()
	if !strings.Contains(out, "ok   docs") || !strings.Contains(out, "FAIL broken") || !strings.Contains(out, "1 connected, 1 failed") {
		t.Fatalf("unexpected status rendering:\n%s", out)
	}
}
