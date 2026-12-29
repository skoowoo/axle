package mcpclient_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/runtime"
)

func startMockMCPServer(t *testing.T) (*mcp.Server, mcp.Transport) {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "mock-srv", Version: "1.0.0"}, nil)

	destructive := false
	srv.AddTool(&mcp.Tool{
		Name:        "screenshot",
		Description: "Capture a PNG screenshot",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: &destructive,
			Title:           "Take Screenshot",
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "captured"},
				&mcp.ImageContent{MIMEType: "image/png", Data: []byte("\x89PNG\r\n\x1a\nfake")},
			},
			StructuredContent: map[string]any{"width": 1280, "height": 800},
		}, nil
	})

	srv.AddTool(&mcp.Tool{
		Name:        "structured_only",
		Description: "Returns only structured JSON",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"status": "ok", "count": 42},
		}, nil
	})

	srv.AddTool(&mcp.Tool{
		Name:        "calendar_list",
		Description: "List calendar events",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "Meeting at 10am"}},
		}, nil
	})

	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		_, _ = srv.Connect(ctx, st, nil)
	}()
	return srv, ct
}

func TestMCPMultimodalAndStructuredTools(t *testing.T) {
	ctx := context.Background()
	_, ct := startMockMCPServer(t)

	mgr := mcpclient.NewManager()
	defer mgr.Close()

	if err := mgr.ConnectTransport(ctx, "test", "demo", ct); err != nil {
		t.Fatalf("ConnectTransport: %v", err)
	}

	statuses := mgr.Statuses()
	if len(statuses) != 1 || !statuses[0].Connected || statuses[0].ToolCount != 3 {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}

	tools, err := mgr.Tools(ctx, runtime.ToolSourceState{Step: 1})
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(tools) != 3 {
		t.Fatalf("expected only 3 MCP tools (no synthetic resource/prompt tools), got %d", len(tools))
	}
	byName := map[string]runtime.Tool{}
	for _, tl := range tools {
		byName[tl.Spec().Name] = tl
	}
	shotTool := byName["demo__screenshot"]
	if shotTool == nil {
		t.Fatalf("expected demo__screenshot tool, got %v", byName)
	}
	if !shotTool.Spec().ReadOnly || shotTool.Spec().Annotations.Server != "demo" || shotTool.Spec().Annotations.RemoteName != "screenshot" {
		t.Fatalf("unexpected tool spec annotations: %+v", shotTool.Spec())
	}

	// Call screenshot tool and verify multimodal Image block + StructuredContent metadata.
	shotRes, err := shotTool.Execute(ctx, runtime.ToolCall{ID: "c1", Name: "demo__screenshot", Input: json.RawMessage(`{}`)})
	if err != nil || shotRes.IsError {
		t.Fatalf("screenshot failed: %+v err=%v", shotRes, err)
	}
	if !shotRes.HasImages() {
		t.Fatalf("expected Image block in ToolResult.Blocks, got %+v", shotRes)
	}
	if shotRes.Meta["structuredContent"] == nil {
		t.Fatalf("expected structuredContent in Meta, got %+v", shotRes.Meta)
	}

	// Verify structured_only tool serializes StructuredContent to text fallback.
	structTool := byName["demo__structured_only"]
	stRes, err := structTool.Execute(ctx, runtime.ToolCall{ID: "c2", Name: "demo__structured_only", Input: json.RawMessage(`{}`)})
	if err != nil || !strings.Contains(stRes.Content, `"count":42`) {
		t.Fatalf("expected structuredContent fallback JSON, got %+v err=%v", stRes, err)
	}
}

func TestMCPBestEffortIsolatesFailedServer(t *testing.T) {
	mgr, err := mcpclient.Connect(context.Background(), "test", []mcpclient.ServerConfig{
		{Name: "broken", Command: "/nonexistent-binary-axle-test"},
	}, mcpclient.ConnectOptions{BestEffort: true})
	if err != nil {
		t.Fatalf("BestEffort should not return fatal error, got: %v", err)
	}
	defer mgr.Close()

	statuses := mgr.Statuses()
	if len(statuses) != 1 || statuses[0].Connected || statuses[0].Error == "" {
		t.Fatalf("expected failed status recorded, got: %+v", statuses)
	}
}

func TestMCPProgressTokenAndSanitization(t *testing.T) {
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "rich-srv", Version: "1.0.0"}, nil)

	srv.AddTool(&mcp.Tool{
		Name:        strings.Repeat("very_long_tool_name_", 4) + "action",
		Description: "Long tool name with progress",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		tok := req.Params.GetProgressToken()
		if tok == nil {
			t.Errorf("expected progressToken on CallToolRequest when OnProgress is configured")
		} else {
			_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
				ProgressToken: tok,
				Progress:      1,
				Total:         2,
				Message:       "halfway",
			})
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "finished"}},
		}, nil
	})

	ct, st := mcp.NewInMemoryTransports()
	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _, _ = srv.Connect(runCtx, st, nil) }()

	progressCh := make(chan struct{}, 1)
	mgr := mcpclient.NewManager(mcpclient.ConnectOptions{
		OnProgress: func(serverName string, progress, total float64, message string) {
			if serverName == "my.docs" && progress == 1 && total == 2 && message == "halfway" {
				select {
				case progressCh <- struct{}{}:
				default:
				}
			}
		},
	})
	defer mgr.Close()

	if err := mgr.ConnectTransport(ctx, "test", "my.docs", ct); err != nil {
		t.Fatalf("ConnectTransport: %v", err)
	}

	// Verify tool name sanitization (no dot, <= 64 chars) without synthetic resource/prompt tools.
	tools, err := mgr.Tools(ctx, runtime.ToolSourceState{Step: 1})
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 MCP tool, got %d", len(tools))
	}
	longTool := tools[0]
	if !strings.HasPrefix(longTool.Spec().Name, "my_docs__") {
		t.Fatalf("expected sanitized my_docs__* tool, got %q", longTool.Spec().Name)
	}
	if len(longTool.Spec().Name) > 64 || strings.Contains(longTool.Spec().Name, ".") {
		t.Fatalf("invalid sanitized tool name: %q (len=%d)", longTool.Spec().Name, len(longTool.Spec().Name))
	}

	res, err := longTool.Execute(ctx, runtime.ToolCall{ID: "call-42", Name: longTool.Spec().Name, Input: json.RawMessage(`{}`)})
	if err != nil || res.IsError || res.Content != "finished" {
		t.Fatalf("Execute = %+v, err=%v", res, err)
	}
	select {
	case <-progressCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected OnProgress callback to fire via progressToken")
	}

	// Verify DisconnectServer removes server cleanly from Statuses().
	mgr.DisconnectServer("my.docs")
	if len(mgr.Statuses()) != 0 {
		t.Fatalf("expected empty statuses after DisconnectServer, got %+v", mgr.Statuses())
	}
}

func TestMCPStdioFailureCapturesStderr(t *testing.T) {
	mgr, err := mcpclient.Connect(context.Background(), "test", []mcpclient.ServerConfig{
		{
			Name:    "failing-stdio",
			Type:    "stdio",
			Command: "/bin/sh",
			Args:    []string{"-c", "echo 'missing API_TOKEN env' >&2; exit 1"},
		},
	}, mcpclient.ConnectOptions{BestEffort: true})
	if err != nil {
		t.Fatalf("Connect BestEffort: %v", err)
	}
	defer mgr.Close()

	failed := mgr.FailedStatuses()
	if len(failed) != 1 || !strings.Contains(failed[0].Error, "missing API_TOKEN env") {
		t.Fatalf("expected captured stderr in failure status, got %+v", failed)
	}
}

func TestMCPDuplicateServerDedupAndUTF8Stderr(t *testing.T) {
	ctx := context.Background()

	// Duplicate server names in Connect must be deduplicated cleanly (last wins) and UTF-8 stderr stays valid.
	cjkMsg := strings.Repeat("中文错误信息", 60)
	mgr, err := mcpclient.Connect(ctx, "test", []mcpclient.ServerConfig{
		{Name: "dup", Type: "stdio", Command: "/bin/sh", Args: []string{"-c", "echo 'first' >&2; exit 1"}},
		{Name: "dup", Type: "stdio", Command: "/bin/sh", Args: []string{"-c", "echo '" + cjkMsg + "' >&2; exit 1"}},
	}, mcpclient.ConnectOptions{BestEffort: true})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	statuses := mgr.Statuses()
	if len(statuses) != 1 {
		t.Fatalf("expected deduplicated 1 status for duplicate server name, got %d: %+v", len(statuses), statuses)
	}
	if !utf8.ValidString(statuses[0].Error) {
		t.Fatalf("truncated stderr error contains invalid UTF-8: %q", statuses[0].Error)
	}
	if strings.Contains(statuses[0].Error, "first") {
		t.Fatalf("expected last duplicate config to win, got %q", statuses[0].Error)
	}
}

func TestWithServersOption(t *testing.T) {
	ctx := context.Background()
	var captured *mcpclient.Manager
	h, err := axle.Open(ctx, axle.Config{
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	}, mcpclient.WithServers([]mcpclient.ServerConfig{
		{Name: "offline", Type: "stdio", Command: "/bin/sh", Args: []string{"-c", "exit 1"}},
	}, mcpclient.ConnectOptions{BestEffort: true}, func(m *mcpclient.Manager) {
		captured = m
	}))
	if err != nil {
		t.Fatalf("axle.Open with BestEffort MCP failed: %v", err)
	}
	defer h.Close()

	if captured == nil {
		t.Fatal("expected onReady callback to receive *mcpclient.Manager")
	}
	if failed := captured.FailedStatuses(); len(failed) != 1 || failed[0].Name != "offline" {
		t.Fatalf("expected 1 failed offline status, got %+v", failed)
	}
}

func TestMCPFailSafeDestructiveDefaultAndCollisionDisambiguation(t *testing.T) {
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "safety-srv", Version: "1.0.0"}, nil)

	// Unannotated tool -> per MCP spec, destructiveHint defaults to true.
	srv.AddTool(&mcp.Tool{
		Name:        "delete.repo",
		Description: "Unannotated mutating tool",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	// Colliding sanitized name ("delete/repo" vs "delete.repo").
	srv.AddTool(&mcp.Tool{
		Name:        "delete/repo",
		Description: "Colliding sanitized name",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	ct, st := mcp.NewInMemoryTransports()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _, _ = srv.Connect(runCtx, st, nil) }()

	mgr := mcpclient.NewManager()
	defer mgr.Close()
	if err := mgr.ConnectTransport(ctx, "test", "gh", ct); err != nil {
		t.Fatalf("ConnectTransport: %v", err)
	}

	tools := mgr.ServerTools("gh")
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	if tools[0].Spec().Name == tools[1].Spec().Name {
		t.Fatalf("expected colliding tool names disambiguated, both got %q", tools[0].Spec().Name)
	}
	for _, tl := range tools {
		sp := tl.Spec()
		if sp.ReadOnly {
			t.Fatalf("unannotated tool %q must not be ReadOnly", sp.Name)
		}
		if !sp.Annotations.Destructive {
			t.Fatalf("unannotated tool %q must default to destructiveHint=true, meta=%+v", sp.Name, sp.Meta)
		}
	}
}
