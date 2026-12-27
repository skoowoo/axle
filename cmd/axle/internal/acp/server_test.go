package acp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/cmd/axle/internal/acp"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

type echoProvider struct{}

func (echoProvider) ID() string { return "echo" }

func (echoProvider) ListModels(_ context.Context) ([]runtime.ModelInfo, error) { return nil, nil }

func (echoProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	text := "echo: " + req.Messages[len(req.Messages)-1].Text()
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

func TestACPInitializeNewPrompt(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"hello acp"}]}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(
			runtime.WithProvider(echoProvider{}),
			runtime.WithEventSinks(cfg.Sink),
		)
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
	store, err := session.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(
			runtime.WithProvider(echoProvider{}),
			runtime.WithSessionStore(store),
			runtime.WithEventSinks(cfg.Sink),
		)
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
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(runtime.WithProvider(echoProvider{}), runtime.WithEventSinks(cfg.Sink))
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
	factory := func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(runtime.WithProvider(blockProvider{started: started}), runtime.WithEventSinks(cfg.Sink))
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

func TestACPSetModeUpdatesLivePermissionPolicy(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-mode","permissionMode":"permissive"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/set_mode","params":{"sessionId":"sess-mode","modeId":"readonly"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"sess-mode","prompt":[{"type":"text","text":"write"}]}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(
			runtime.WithProvider(writeProvider{}),
			runtime.WithTools(tool.DefaultBuiltins(memFS, nil)...),
			runtime.WithPermissionPolicy(permission.NewModePolicy(cfg.PermissionMode)),
			runtime.WithEventSinks(cfg.Sink),
		)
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
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(runtime.WithProvider(echoProvider{}), runtime.WithEventSinks(cfg.Sink))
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
	store, err := session.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(
			runtime.WithProvider(echoProvider{}),
			runtime.WithSessionStore(store),
			runtime.WithEventSinks(cfg.Sink),
		)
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
	factory := func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(runtime.WithProvider(blockProvider{started: started}), runtime.WithEventSinks(cfg.Sink))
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
	srv := acp.NewServer("0.1.0-test", func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		if len(cfg.MCPServers) != 1 {
			t.Errorf("expected mcp server, got %+v", cfg.MCPServers)
		} else {
			gotHeaders = cfg.MCPServers[0].Headers
		}
		ag, err := runtime.New(runtime.WithProvider(echoProvider{}), runtime.WithEventSinks(cfg.Sink))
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
	store, err := session.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, cfg acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(
			runtime.WithProvider(deployProvider{}),
			runtime.WithTools(tool.NewFuncTool("deploy", "deploy", func(_ context.Context, in struct {
				Version string `json:"version"`
			}) (string, error) {
				return "deployed " + in.Version, nil
			})),
			runtime.WithPermissionPolicy(permission.NewModePolicy(permission.ModeSupervised)),
			runtime.WithApprover(cfg.Approver),
			runtime.WithSessionStore(store),
			runtime.WithEventSinks(cfg.Sink),
		)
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
	var createdAgent *runtime.Agent
	modeSetCalls := 0
	factory := func(_ context.Context, sc acp.SessionConfig) (*runtime.Agent, func(), error) {
		ag, err := runtime.New(
			runtime.WithProvider(echoProvider{}),
			runtime.WithContextWindow(200_000),
		)
		createdAgent = ag
		if sc.RegisterModeSetter != nil {
			sc.RegisterModeSetter(func(m permission.Mode) error {
				modeSetCalls++
				return nil
			})
		}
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
	if modeSetCalls != 1 {
		t.Fatalf("expected modeSetter called once (only when mode changed), got %d", modeSetCalls)
	}
	if !strings.Contains(raw, `"sessionUpdate":"current_mode_update"`) || !strings.Contains(raw, `"modeId":"readonly"`) {
		t.Fatalf("expected current_mode_update notification on mode config change, got:\n%s", raw)
	}
}
