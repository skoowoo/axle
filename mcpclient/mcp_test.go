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

	srv.AddResource(&mcp.Resource{
		URI:         "note://daily/2026-12-24",
		Name:        "Daily Note",
		Description: "Today's notes",
		MIMEType:    "text/markdown",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/markdown", Text: "# Today\nShip axle P0.\n"},
			},
		}, nil
	})

	srv.AddPrompt(&mcp.Prompt{
		Name:        "summarize",
		Description: "Summarize a topic",
		Arguments: []*mcp.PromptArgument{
			{Name: "topic", Description: "Topic name", Required: true},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		topic := req.Params.Arguments["topic"]
		return &mcp.GetPromptResult{
			Description: "Summary prompt",
			Messages: []*mcp.PromptMessage{
				{Role: "user", Content: &mcp.TextContent{Text: "Summarize: " + topic}},
			},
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

func TestMCPMultimodalStructuredResourcesAndPrompts(t *testing.T) {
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

	tools, err := mgr.Tools(ctx, 1, nil)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	byName := map[string]runtime.Tool{}
	for _, tl := range tools {
		byName[tl.Spec().Name] = tl
	}
	shotTool := byName["demo__screenshot"]
	if shotTool == nil {
		t.Fatalf("expected demo__screenshot tool, got %v", byName)
	}
	if !shotTool.Spec().ReadOnly || shotTool.Spec().Meta["mcp_server"] != "demo" {
		t.Fatalf("unexpected tool spec metadata: %+v", shotTool.Spec())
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

	// Verify Resources API and opt-in ResourceTools().
	resources, err := mgr.ListResources(ctx)
	if err != nil || len(resources) != 1 || resources[0].URI != "note://daily/2026-12-24" {
		t.Fatalf("ListResources = %+v, err=%v", resources, err)
	}
	rc, err := mgr.ReadResource(ctx, "demo", "note://daily/2026-12-24")
	if err != nil || !strings.Contains(rc.Text, "Ship axle P0.") {
		t.Fatalf("ReadResource = %+v, err=%v", rc, err)
	}
	if len(mgr.ResourceTools()) != 2 || len(mgr.PromptTools()) != 2 {
		t.Fatalf("expected 2 resource tools and 2 prompt tools")
	}

	// Verify Prompts API.
	prompts, err := mgr.ListPrompts(ctx)
	if err != nil || len(prompts) != 1 || prompts[0].Name != "summarize" {
		t.Fatalf("ListPrompts = %+v, err=%v", prompts, err)
	}
	pMsgs, err := mgr.GetPrompt(ctx, "demo", "summarize", map[string]string{"topic": "MCP"})
	if err != nil || len(pMsgs) != 1 || pMsgs[0].Content != "Summarize: MCP" {
		t.Fatalf("GetPrompt = %+v, err=%v", pMsgs, err)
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

func TestMCPProgressTokenAutoAuxToolsTemplatesAndSanitization(t *testing.T) {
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

	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "repo://files/{path}",
		Name:        "Repo File",
		Description: "Read file by path",
		MIMEType:    "text/plain",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "ok"}},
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

	// Verify tool name sanitization (no dot, <= 64 chars) + auto-included resource tools.
	tools, err := mgr.Tools(ctx, 1, nil)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	var longTool runtime.Tool
	hasResList := false
	for _, tl := range tools {
		name := tl.Spec().Name
		if name == "mcp_list_resources" {
			hasResList = true
			continue
		}
		if strings.HasPrefix(name, "my_docs__") {
			longTool = tl
		}
	}
	if !hasResList {
		t.Fatal("expected mcp_list_resources auto-exposed when server advertises resources")
	}
	if longTool == nil {
		t.Fatalf("expected sanitized my_docs__* tool, got %d tools", len(tools))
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

	templates, err := mgr.ListResourceTemplates(ctx)
	if err != nil || len(templates) != 1 || templates[0].URITemplate != "repo://files/{path}" {
		t.Fatalf("ListResourceTemplates = %+v, err=%v", templates, err)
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
		DisableWorkspace: true,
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
