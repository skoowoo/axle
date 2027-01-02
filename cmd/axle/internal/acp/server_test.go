package acp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/cmd/axle/internal/acp"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	sessionstore "github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/workspace"
)

type echoProvider struct{}

func (echoProvider) ID() string { return "echo" }

func (echoProvider) ListModels(_ context.Context) ([]runtime.ModelInfo, error) { return nil, nil }

func (echoProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	text := "echo: " + lastPersistedMessageText(req)
	return &oneShotStream{
		evs: []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: text},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		},
	}, nil
}

type oneShotStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *oneShotStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}

func (s *oneShotStream) Close() error { return nil }

func lastPersistedMessageText(req runtime.ModelRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if !req.Messages[i].Ephemeral {
			return req.Messages[i].Text()
		}
	}
	return ""
}

func openACPHarness(cfg axle.Config, contextWindow int, checker runtime.PermissionChecker) (*axle.Harness, error) {
	h, err := axle.Open(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	if contextWindow > 0 {
		h.SetContextWindow(contextWindow)
	}
	if checker != nil {
		h.SetPermissionChecker(checker)
	}
	return h, nil
}

func TestACPInitializeNewPrompt(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"hello acp"}]}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}, strings.NewReader(input), &out)

	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	raw := out.String()
	if !strings.Contains(raw, `"agentInfo":{"name":"axle"`) {
		t.Fatalf("missing initialize agentInfo: %s", raw)
	}
	if !strings.Contains(raw, `"sessionId":"sess-1"`) {
		t.Fatalf("missing session/new result: %s", raw)
	}
	if !strings.Contains(raw, `"echo: hello acp"`) {
		t.Fatalf("missing streamed agent_message_chunk: %s", raw)
	}
	if !strings.Contains(raw, `"stopReason":"end_turn"`) {
		t.Fatalf("missing prompt stopReason: %s", raw)
	}
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid json line %q: %v", line, err)
		}
	}
}

func TestACPLoadReplaysHistory(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: store},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}

	var first bytes.Buffer
	srv := acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-load"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-load","prompt":[{"type":"text","text":"hello load"}]}}`,
	}, "\n")+"\n"), &first)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	var second bytes.Buffer
	srv = acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"sess-load","cwd":"/tmp","mcpServers":[]}}`,
	}, "\n")+"\n"), &second)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("load Serve: %v", err)
	}
	raw := second.String()
	if !strings.Contains(raw, `"sessionUpdate":"user_message_chunk"`) || !strings.Contains(raw, "hello load") {
		t.Fatalf("expected history replay, got: %s", raw)
	}
}

func TestACPCancelRepliesWhenIDPresent(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-cancel"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/cancel","params":{"sessionId":"sess-cancel"}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}, strings.NewReader(input), &out)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !strings.Contains(out.String(), `"id":3`) {
		t.Fatalf("expected cancel reply, got: %s", out.String())
	}
}

type blockProvider struct {
	started chan struct{}
}

func (blockProvider) ID() string { return "block" }
func (blockProvider) ListModels(_ context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p blockProvider) Stream(ctx context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	select {
	case <-p.started:
	default:
		close(p.started)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestACPRejectsConcurrentPrompt(t *testing.T) {
	started := make(chan struct{})
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: blockProvider{started: started}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}

	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- acp.NewServer("0.1.0-test", factory, pr, &out).Serve(context.Background())
	}()

	write := func(line string) {
		if _, err := io.WriteString(pw, line+"\n"); err != nil {
			t.Errorf("write: %v", err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-busy"}}}`)
	write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-busy","prompt":[{"type":"text","text":"one"}]}}`)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first prompt did not start")
	}
	write(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"sess-busy","prompt":[{"type":"text","text":"two"}]}}`)
	write(`{"jsonrpc":"2.0","id":5,"method":"session/cancel","params":{"sessionId":"sess-busy"}}`)
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	raw := out.String()
	if !strings.Contains(raw, "session is busy") {
		t.Fatalf("expected busy rejection, got: %s", raw)
	}
}

type writeProvider struct{}

func (writeProvider) ID() string { return "write" }
func (writeProvider) ListModels(_ context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (writeProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	for _, m := range req.Messages {
		if m.Role == runtime.RoleTool {
			return &oneShotStream{evs: []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "after tool"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}}, nil
		}
	}
	return &oneShotStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
			ID: "w1", Name: "write", Input: json.RawMessage(`{"path":"/blocked.md","content":"nope"}`),
		}},
		{Type: runtime.ModelEventDone, StopReason: "tool_use"},
	}}, nil
}

func TestACPSetModeUpdatesLivePermissionChecker(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-mode","permissionMode":"permissive"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/set_mode","params":{"sessionId":"sess-mode","modeId":"readonly"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"sess-mode","prompt":[{"type":"text","text":"write"}]}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := openACPHarness(axle.Config{
			Model:     axle.ModelConfig{LLMProvider: writeProvider{}},
			Tools:     axle.ToolsConfig{Static: builtin.DefaultWorkspaceTools(memFS, nil)},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		}, 0, permission.NewModeChecker(cfg.PermissionMode))
		return ag, nil, err
	}, strings.NewReader(input), &out)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if len(memFS.Snapshot()) != 0 {
		t.Fatalf("expected set_mode readonly to block writes, files=%v output=%s", memFS.Snapshot(), out.String())
	}
}

func TestACPInitializeAdvertisesV1Capabilities(t *testing.T) {
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"session":{"compaction":{},"notices":{}}}}}` + "\n"
	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}, strings.NewReader(input), &out)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	raw := out.String()
	for _, want := range []string{`"loadSession":true`, `"resume":{}`, `"systemPrompt"`, `"local.axle/steer":true`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}
}

func TestACPResumeDoesNotReplay(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: store},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}

	var first bytes.Buffer
	srv := acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-resume"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-resume","prompt":[{"type":"text","text":"hello resume"}]}}`,
	}, "\n")+"\n"), &first)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	var second bytes.Buffer
	srv = acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"sess-resume","cwd":"/tmp","mcpServers":[]}}`,
	}, "\n")+"\n"), &second)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("resume Serve: %v", err)
	}
	if strings.Contains(second.String(), "hello resume") {
		t.Fatalf("session/resume should not replay history, got: %s", second.String())
	}
}

func TestACPSteerDuringRun(t *testing.T) {
	started := make(chan struct{})
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: blockProvider{started: started}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}

	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- acp.NewServer("0.1.0-test", factory, pr, &out).Serve(context.Background())
	}()

	write := func(line string) {
		if _, err := io.WriteString(pw, line+"\n"); err != nil {
			t.Errorf("write: %v", err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-steer"}}}`)
	write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-steer","prompt":[{"type":"text","text":"one"}]}}`)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt did not start")
	}
	write(`{"jsonrpc":"2.0","id":4,"method":"_local.axle/session/steer","params":{"sessionId":"sess-steer","message":"stop"}}`)
	write(`{"jsonrpc":"2.0","id":5,"method":"session/cancel","params":{"sessionId":"sess-steer"}}`)
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !strings.Contains(out.String(), `"accepted":true`) {
		t.Fatalf("expected steer accepted, got: %s", out.String())
	}
}

func TestACPResourceLinkAndMCPHeaderList(t *testing.T) {
	var gotHeaders map[string]string
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[{"name":"docs","type":"http","url":"http://127.0.0.1:9","headers":[{"name":"X-Run","value":"abc"}]}],"_meta":{"sessionId":"sess-link"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-link","prompt":[{"type":"resource_link","uri":"file:///tmp/a.md","name":"a.md"}]}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		if len(cfg.MCPServers) != 1 {
			t.Errorf("expected mcp server, got %+v", cfg.MCPServers)
		} else {
			gotHeaders = cfg.MCPServers[0].Headers
		}
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}, strings.NewReader(input), &out)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if gotHeaders["X-Run"] != "abc" {
		t.Fatalf("expected ACP header list to decode, got %#v", gotHeaders)
	}
	if !strings.Contains(out.String(), "resource_link") {
		t.Fatalf("expected resource_link to reach the model, got: %s", out.String())
	}
}

type deployProvider struct{}

func (deployProvider) ID() string { return "deploy" }
func (deployProvider) ListModels(_ context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (deployProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	for _, m := range req.Messages {
		if m.Role == runtime.RoleTool {
			return &oneShotStream{evs: []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "deploy finished"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}}, nil
		}
	}
	return &oneShotStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
			ID: "d1", Name: "deploy", Input: json.RawMessage(`{"version":"v2"}`),
		}},
		{Type: runtime.ModelEventDone, StopReason: "tool_use"},
	}}, nil
}

func TestACPSuspendAndResume(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := openACPHarness(axle.Config{
			Model: axle.ModelConfig{LLMProvider: deployProvider{}},
			Tools: axle.ToolsConfig{Static: []runtime.Tool{tool.NewFunc("deploy", "deploy", func(_ context.Context, in struct {
				Version string `json:"version"`
			}) (string, error) {
				return "deployed " + in.Version, nil
			})}},
			Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
			Permission: axle.PermissionConfig{Approver: cfg.Approver},
			Session:    axle.SessionConfig{Store: store},
			Sinks:      []runtime.EventSink{cfg.Sink},
		}, 0, permission.NewModeChecker(permission.ModeSupervised))
		return ag, nil, err
	}

	var first bytes.Buffer
	srv := acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-suspend","approvalMode":"suspend","permissionMode":"supervised"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-suspend","prompt":[{"type":"text","text":"deploy"}]}}`,
	}, "\n")+"\n"), &first)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !strings.Contains(first.String(), `"local.axle/stopReason":"suspended"`) {
		t.Fatalf("expected suspended prompt result, got: %s", first.String())
	}

	var token string
	for _, line := range strings.Split(strings.TrimSpace(first.String()), "\n") {
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		result, _ := msg["result"].(map[string]any)
		meta, _ := result["_meta"].(map[string]any)
		suspended, _ := meta["local.axle/suspended"].(map[string]any)
		if tok, _ := suspended["token"].(string); tok != "" {
			token = tok
		}
	}
	if token == "" {
		t.Fatalf("missing suspend token: %s", first.String())
	}

	var second bytes.Buffer
	srv = acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"sess-suspend","cwd":"/tmp","mcpServers":[],"_meta":{"approvalMode":"suspend","permissionMode":"supervised"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"_local.axle/session/resume","params":{"sessionId":"sess-suspend","token":"` + token + `","approved":true}}`,
	}, "\n")+"\n"), &second)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("resume Serve: %v", err)
	}
	if !strings.Contains(second.String(), "deploy finished") {
		t.Fatalf("expected resumed run to finish, got: %s", second.String())
	}
}

func TestACPSetModelSyncsContextWindowAndConfigOptionModeOnlyWhenChanged(t *testing.T) {
	var createdAgent *axle.Harness
	factory := func(_ context.Context, sc acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := openACPHarness(axle.Config{
			Model:      axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
			Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: sc.PermissionMode}},
			Session:    axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
		}, 200_000, nil)
		createdAgent = ag
		return ag, nil, err
	}

	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join([]string{
		`{not valid json`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"s-cfg","permissionMode":"supervised"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/set_model","params":{"sessionId":"s-cfg","modelId":"deepseek/deepseek-flash"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"s-cfg","configId":"reasoning","value":"high"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":"s-cfg","configId":"mode","value":"readonly"}}`,
	}, "\n")+"\n"), &out)
	srv.SetModelLister(func(context.Context) ([]runtime.ModelInfo, error) {
		return []runtime.ModelInfo{
			{ID: "deepseek/deepseek-flash", Label: "DeepSeek Flash", ContextWindow: 1_000_000},
		}, nil
	})
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	raw := out.String()
	if !strings.Contains(raw, `"code":-32700`) {
		t.Fatalf("expected JSON-RPC -32700 parse error for malformed line, got:\n%s", raw)
	}
	if createdAgent == nil || createdAgent.ContextWindow() != 1_000_000 {
		t.Fatalf("expected session/set_model to sync ContextWindow=1000000, got %v", createdAgent)
	}
	if createdAgent.PermissionEngine().Mode() != permission.ModeReadOnly {
		t.Fatalf("expected permission mode updated to readonly, got %s", createdAgent.PermissionEngine().Mode())
	}
	if !strings.Contains(raw, `"sessionUpdate":"current_mode_update"`) || !strings.Contains(raw, `"modeId":"readonly"`) {
		t.Fatalf("expected current_mode_update notification on mode config change, got:\n%s", raw)
	}
}

func TestACPSequentialPromptsDoNotCancelNextRun(t *testing.T) {
	c := startACP(t, echoFactory, nil)
	defer c.close()

	c.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	c.waitContains(`"id":1`)
	c.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-seq"}}}`)
	c.waitContains(`"id":2`)

	for i := 3; i < 15; i++ {
		c.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":"sess-seq","prompt":[{"type":"text","text":"msg-%d"}]}}`, i, i))
		line := c.waitContains(fmt.Sprintf(`"id":%d`, i))
		if !strings.Contains(line, `"stopReason":"end_turn"`) {
			t.Fatalf("prompt %d did not complete with end_turn: %s", i, line)
		}
	}
}

func TestACPEOFDuringPermissionWaitDoesNotDeadlock(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := openACPHarness(axle.Config{
			Model:      axle.ModelConfig{LLMProvider: writeProvider{}},
			Tools:      axle.ToolsConfig{Static: builtin.DefaultWorkspaceTools(memFS, nil)},
			Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
			Permission: axle.PermissionConfig{Approver: cfg.Approver},
			Session:    axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:      []runtime.EventSink{cfg.Sink},
		}, 0, permission.NewModeChecker(cfg.PermissionMode))
		return ag, nil, err
	}
	c := startACP(t, factory, nil)
	c.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	c.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-eof","permissionMode":"supervised"}}}`)
	c.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-eof","prompt":[{"type":"text","text":"write"}]}}`)
	c.waitContains(`"method":"session/request_permission"`)

	// Simulate client crash / EOF without answering permission or cancelling context.
	_ = c.in.Close()
	select {
	case err := <-c.done:
		if err != nil {
			t.Fatalf("Serve returned error on EOF: %v", err)
		}
	case <-time.After(3 * time.Second):
		c.cancel()
		t.Fatal("Serve deadlocked on EOF while waiting for session/request_permission")
	}
}

func TestACPCloseDuringRunningPromptDefersCleanup(t *testing.T) {
	started := make(chan struct{})
	runFinished := atomic.Bool{}
	cleanupCalled := make(chan bool, 1)

	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model: axle.ModelConfig{LLMProvider: funcProvider(func(ctx context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
				close(started)
				<-ctx.Done()
				time.Sleep(30 * time.Millisecond)
				runFinished.Store(true)
				return nil, ctx.Err()
			})},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		cleanup := func() {
			cleanupCalled <- runFinished.Load()
		}
		return ag, cleanup, err
	}

	c := startACP(t, factory, nil)
	defer c.close()

	c.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	c.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-close-busy"}}}`)
	c.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-close-busy","prompt":[{"type":"text","text":"block"}]}}`)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt did not start")
	}
	c.write(`{"jsonrpc":"2.0","id":4,"method":"session/close","params":{"sessionId":"sess-close-busy"}}`)
	c.waitContains(`"id":4`)

	select {
	case finishedBeforeCleanup := <-cleanupCalled:
		if !finishedBeforeCleanup {
			t.Fatal("cleanup was invoked before running prompt finished")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deferred cleanup was never invoked")
	}
}

type funcProvider func(context.Context, runtime.ModelRequest) (runtime.ModelStream, error)

func (funcProvider) ID() string                                              { return "fn" }
func (funcProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) { return nil, nil }
func (f funcProvider) Stream(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	return f(ctx, req)
}

func TestACPLoadAndResumeNonExistentReturn32002AndCleanup(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var cleanups atomic.Int32
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: store},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, func() { cleanups.Add(1) }, err
	}
	raw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"missing-load","cwd":"/tmp"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/resume","params":{"sessionId":"missing-resume","cwd":"/tmp"}}`,
	)
	if strings.Count(raw, `"code":-32002`) != 2 {
		t.Fatalf("expected two -32002 session not found errors, got:\n%s", raw)
	}
	if cleanups.Load() != 2 {
		t.Fatalf("expected failed load/resume to invoke cleanup twice, got %d", cleanups.Load())
	}
}

func TestACPPermissionCancelledStopsRun(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := openACPHarness(axle.Config{
			Model:      axle.ModelConfig{LLMProvider: writeProvider{}},
			Tools:      axle.ToolsConfig{Static: builtin.DefaultWorkspaceTools(memFS, nil)},
			Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
			Permission: axle.PermissionConfig{Approver: cfg.Approver},
			Session:    axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:      []runtime.EventSink{cfg.Sink},
		}, 0, permission.NewModeChecker(cfg.PermissionMode))
		return ag, nil, err
	}
	c := startACP(t, factory, nil)
	defer c.close()

	c.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	c.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-perm-cancel","permissionMode":"supervised"}}}`)
	c.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-perm-cancel","prompt":[{"type":"text","text":"write"}]}}`)
	line := c.waitContains(`"method":"session/request_permission"`)
	if !strings.Contains(line, `"status":"pending"`) {
		t.Fatalf("expected pending status on request_permission toolCall: %s", line)
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		t.Fatal(err)
	}
	id, _ := json.Marshal(req["id"])
	c.write(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":{"outcome":{"outcome":"cancelled"}}}`)
	reply := c.waitContains(`"id":3`)
	if !strings.Contains(reply, `"stopReason":"cancelled"`) {
		t.Fatalf("expected stopReason=cancelled after cancelled permission, got: %s", reply)
	}
	if len(memFS.Snapshot()) != 0 {
		t.Fatalf("expected cancelled permission to skip write, files=%v", memFS.Snapshot())
	}
}

func TestACPAxleEventsOptInAndLocationsFormat(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := openACPHarness(axle.Config{
			Model:     axle.ModelConfig{LLMProvider: writeProvider{}},
			Tools:     axle.ToolsConfig{Static: builtin.DefaultWorkspaceTools(memFS, nil)},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		}, 0, permission.NewModeChecker(permission.ModePermissive))
		return ag, nil, err
	}

	// Default: _local.axle/session/event is NOT emitted.
	defaultRaw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-no-ext"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-no-ext","prompt":[{"type":"text","text":"write"}]}}`,
	)
	if strings.Contains(defaultRaw, `"method":"_local.axle/session/event"`) {
		t.Fatalf("expected _local.axle/session/event disabled by default, got:\n%s", defaultRaw)
	}
	if strings.Contains(defaultRaw, `"locations":[{`) && strings.Contains(defaultRaw, `"action":`) {
		t.Fatalf("expected ACP tool_call_update locations to omit non-standard action field, got:\n%s", defaultRaw)
	}

	// Opt-in: clientCapabilities._meta["local.axle/events"] = true enables raw events.
	optInRaw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"_meta":{"local.axle/events":true}}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-ext"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-ext","prompt":[{"type":"text","text":"write"}]}}`,
	)
	if !strings.Contains(optInRaw, `"method":"_local.axle/session/event"`) {
		t.Fatalf("expected _local.axle/session/event when opted in, got:\n%s", optInRaw)
	}
}

func TestACPSetModeFailurePreservesStateAndDefaultModelPropagates(t *testing.T) {
	var seenModel string
	factory := func(_ context.Context, sc acp.SessionParams) (*axle.Harness, func(), error) {
		seenModel = sc.Model
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:      axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
			Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: sc.PermissionMode}},
			Session:    axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:      []runtime.EventSink{sc.Sink},
		})
		return ag, nil, err
	}

	var out bytes.Buffer
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-def","permissionMode":"supervised"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/set_mode","params":{"sessionId":"sess-def","modeId":"invalid-mode"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"sess-def","configId":"reasoning","value":"high"}}`,
	}, "\n") + "\n"
	srv := acp.NewServer("0.1.0-test", factory, strings.NewReader(input), &out)
	srv.SetDefaultModel("openai/gpt-5")
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if seenModel != "openai/gpt-5" {
		t.Fatalf("expected default model openai/gpt-5 passed to factory, got %q", seenModel)
	}
	raw := out.String()
	if !strings.Contains(raw, "unknown mode") {
		t.Fatalf("expected unknown mode error, got:\n%s", raw)
	}
	// After rejected set_mode, subsequent set_config_option response must still report mode=supervised.
	var id4Line string
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.Contains(line, `"id":4`) {
			id4Line = line
		}
	}
	if !strings.Contains(id4Line, `"id":"mode"`) || !strings.Contains(id4Line, `"currentValue":"supervised"`) {
		t.Fatalf("expected failed set_mode to preserve supervised mode, id=4 line:\n%s", id4Line)
	}
}

type mockSessionAdmin struct {
	onDelete func(sessionID string) error
}

func (m *mockSessionAdmin) ListByCwd(context.Context, string) ([]acp.SessionInfo, error) {
	return nil, nil
}
func (m *mockSessionAdmin) Delete(_ context.Context, sessionID string) error {
	if m.onDelete != nil {
		return m.onDelete(sessionID)
	}
	return nil
}

func TestACPDeleteWaitsForRunningPromptBeforeAdminDelete(t *testing.T) {
	started := make(chan struct{})
	runFinished := atomic.Bool{}
	cleanupDone := atomic.Bool{}
	deleteObservedReady := make(chan bool, 1)

	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model: axle.ModelConfig{LLMProvider: funcProvider(func(ctx context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
				close(started)
				<-ctx.Done()
				time.Sleep(40 * time.Millisecond)
				runFinished.Store(true)
				return nil, ctx.Err()
			})},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, func() { cleanupDone.Store(true) }, err
	}

	admin := &mockSessionAdmin{
		onDelete: func(_ string) error {
			deleteObservedReady <- (runFinished.Load() && cleanupDone.Load())
			return nil
		},
	}
	c := startACP(t, factory, func(srv *acp.Server) {
		srv.SetSessionAdmin(admin)
	})
	defer c.close()

	c.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	c.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-del-busy"}}}`)
	c.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-del-busy","prompt":[{"type":"text","text":"block"}]}}`)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt did not start")
	}
	c.write(`{"jsonrpc":"2.0","id":4,"method":"session/delete","params":{"sessionId":"sess-del-busy"}}`)
	c.waitContains(`"id":4`)

	select {
	case ready := <-deleteObservedReady:
		if !ready {
			t.Fatal("admin.Delete ran before the cancelled prompt and its cleanup completed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("admin.Delete was never called")
	}
}

func TestACPPromptMetaModelUpdatesUsageWindowSize(t *testing.T) {
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model: axle.ModelConfig{LLMProvider: funcProvider(func(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
				return &oneShotStream{evs: []runtime.ModelEvent{
					{Type: runtime.ModelEventTextDelta, Delta: "ok"},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 1200, OutputTokens: 50}},
					{Type: runtime.ModelEventDone, StopReason: "end_turn"},
				}}, nil
			})},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		if err == nil {
			ag.SetContextWindow(128_000)
		}
		return ag, nil, err
	}

	c := startACP(t, factory, func(srv *acp.Server) {
		srv.SetModelLister(func(context.Context) ([]runtime.ModelInfo, error) {
			return []runtime.ModelInfo{
				{ID: "default/128k", ContextWindow: 128_000},
				{ID: "big/1m", ContextWindow: 1_000_000},
			}, nil
		})
	})
	defer c.close()

	c.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	c.waitContains(`"id":1`)
	c.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-cw"}}}`)
	c.waitContains(`"id":2`)
	c.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-cw","prompt":[{"type":"text","text":"big model"}],"_meta":{"model":"big/1m"}}}`)
	c.waitContains(`"size":1000000`)
	c.waitContains(`"id":3`)
	c.write(`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"sess-cw","prompt":[{"type":"text","text":"default model"}]}}`)
	c.waitContains(`"size":128000`)
	c.waitContains(`"id":4`)
}
