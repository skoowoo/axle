package mcpclient_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
