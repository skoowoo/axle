package acp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/cmd/axle/internal/acp"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	sessionstore "github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/workspace"
)

func echoFactory(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
		Sinks:     []runtime.EventSink{cfg.Sink},
	})
	return ag, nil, err
}

func serveACP(t *testing.T, factory acp.SessionFactory, lines ...string) string {
	t.Helper()
	var out bytes.Buffer
	srv := acp.NewServer("0.1.0-test", factory, strings.NewReader(strings.Join(lines, "\n")+"\n"), &out)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return out.String()
}

func TestACPSessionListCloseDelete(t *testing.T) {
	raw := serveACP(t, echoFactory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","additionalDirectories":["/opt/shared"],"_meta":{"sessionId":"sess-admin"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/list","params":{}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/close","params":{"sessionId":"sess-admin"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"session/prompt","params":{"sessionId":"sess-admin","prompt":[{"type":"text","text":"after close"}]}}`,
		`{"jsonrpc":"2.0","id":6,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-del"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"session/delete","params":{"sessionId":"sess-del"}}`,
		`{"jsonrpc":"2.0","id":8,"method":"session/list","params":{}}`,
	)
	if !strings.Contains(raw, `"configOptions"`) || !strings.Contains(raw, `"id":"mode"`) {
		t.Fatalf("expected session/new configOptions, got: %s", raw)
	}
	if !strings.Contains(raw, `"sessionId":"sess-admin"`) {
		t.Fatalf("expected listed session, got: %s", raw)
	}
	if !strings.Contains(raw, `"code":-32002`) || !strings.Contains(raw, `unknown session: sess-admin`) {
		t.Fatalf("expected prompt after close to fail with -32002, got: %s", raw)
	}
	var lastList []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if id, _ := msg["id"].(float64); id != 8 {
			continue
		}
		result, _ := msg["result"].(map[string]any)
		sessions, _ := result["sessions"].([]any)
		for _, item := range sessions {
			if sess, ok := item.(map[string]any); ok {
				lastList = append(lastList, sess)
			}
		}
	}
	for _, sess := range lastList {
		if sess["sessionId"] == "sess-del" {
			t.Fatalf("expected deleted session to leave the list, got: %s", raw)
		}
	}
}

func TestACPSetModelAndConfigOptionReachPrompt(t *testing.T) {
	var mu sync.Mutex
	var gotModel string
	var gotReasoning runtime.ReasoningEffort
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model: axle.ModelConfig{LLMProvider: inspectProvider{onReq: func(req runtime.ModelRequest) {
				mu.Lock()
				gotModel = req.Model
				gotReasoning = req.Reasoning
				mu.Unlock()
			}}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}
	raw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-cfg"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/set_model","params":{"sessionId":"sess-cfg","modelId":"deepseek/deepseek-flash"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/set_config_option","params":{"sessionId":"sess-cfg","configId":"reasoning","value":"high"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"session/set_config_option","params":{"sessionId":"sess-cfg","configId":"reasoning","value":"xhigh"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"session/prompt","params":{"sessionId":"sess-cfg","prompt":[{"type":"text","text":"hi"}]}}`,
	)
	if !strings.Contains(raw, `"currentValue":"medium"`) {
		t.Fatalf("expected default reasoning=medium in session/new configOptions, got: %s", raw)
	}
	if !strings.Contains(raw, `"currentValue":"high"`) {
		t.Fatalf("expected reasoning config update, got: %s", raw)
	}
	if !strings.Contains(raw, `unknown reasoning`) {
		t.Fatalf("expected invalid reasoning error for xhigh, got: %s", raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotModel != "deepseek/deepseek-flash" {
		t.Fatalf("model = %q", gotModel)
	}
	if gotReasoning != runtime.ReasoningHigh {
		t.Fatalf("reasoning = %q", gotReasoning)
	}
}

func TestACPSystemPromptAndExtraDirs(t *testing.T) {
	var got acp.SessionParams
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		got = cfg
		return echoFactory(context.Background(), cfg)
	}
	serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","additionalDirectories":["/data"],"systemPrompt":{"mode":"override","content":[{"type":"text","text":"review only"}]},"_meta":{"sessionId":"sess-sys","extraWritableDirs":["/extra"]}}}`,
	)
	if got.Instructions != "review only" {
		t.Fatalf("instructions = %q", got.Instructions)
	}
	if len(got.ExtraWritableDirs) != 2 || got.ExtraWritableDirs[0] != "/data" || got.ExtraWritableDirs[1] != "/extra" {
		t.Fatalf("extra dirs = %#v", got.ExtraWritableDirs)
	}

	serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-legacy-extra","extraAllowedDirs":["/legacy"]}}}`,
	)
	if len(got.ExtraWritableDirs) != 1 || got.ExtraWritableDirs[0] != "/legacy" {
		t.Fatalf("legacy extraAllowedDirs = %#v", got.ExtraWritableDirs)
	}

	serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","systemPrompt":{"mode":"append","content":[{"type":"text","text":"be brief"}]},"_meta":{"sessionId":"sess-append"}}}`,
	)
	if !strings.Contains(got.Instructions, prompt.DefaultBaseInstructions) || !strings.Contains(got.Instructions, "be brief") {
		t.Fatalf("append instructions = %q", got.Instructions)
	}
}

func TestACPImageAndResourceReachModel(t *testing.T) {
	var mu sync.Mutex
	var last runtime.ModelRequest
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model: axle.ModelConfig{LLMProvider: inspectProvider{onReq: func(req runtime.ModelRequest) {
				mu.Lock()
				last = req
				mu.Unlock()
			}}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}
	serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-media"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-media","prompt":[{"type":"image","mimeType":"image/png","data":"aaaa"},{"type":"resource","resource":{"uri":"file:///tmp/n.md","mimeType":"text/plain","text":"note body"}}]}}`,
	)
	mu.Lock()
	defer mu.Unlock()
	if len(last.Messages) == 0 {
		t.Fatal("expected model request")
	}
	var sawImage, sawResource bool
	for _, msg := range last.Messages {
		if msg.Ephemeral {
			continue
		}
		for _, b := range msg.Blocks {
			if b.Type == runtime.BlockImage && b.ImageData == "aaaa" {
				sawImage = true
			}
			if b.Type == runtime.BlockText && strings.Contains(b.Text, "note body") {
				sawResource = true
			}
		}
	}
	if !sawImage || !sawResource {
		t.Fatalf("expected image and resource blocks, got %+v", last.Messages)
	}
}

func TestACPLoadWithoutReplay(t *testing.T) {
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
	serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-noreplay"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-noreplay","prompt":[{"type":"text","text":"secret history"}]}}`,
	)
	raw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"sess-noreplay","cwd":"/tmp","mcpServers":[],"_meta":{"replay":false}}}`,
	)
	if strings.Contains(raw, "secret history") {
		t.Fatalf("replay:false should skip history, got: %s", raw)
	}
}

func TestACPNoPersistAndResponseFormat(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var gotFormat *runtime.ResponseFormat
	var gotReminder string
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model: axle.ModelConfig{LLMProvider: inspectProvider{onReq: func(req runtime.ModelRequest) {
				gotFormat = req.ResponseFormat
				for _, msg := range req.Messages {
					if strings.Contains(msg.Text(), "cite sources") {
						gotReminder = msg.Text()
					}
				}
			}}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: store},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}
	serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-meta"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-meta","prompt":[{"type":"text","text":"ephemeral"}],"_meta":{"noPersist":true,"reminder":"cite sources","responseFormat":{"name":"decision","schema":{"type":"object"},"strict":true}}}}`,
	)
	if gotFormat == nil || gotFormat.Name != "decision" || !gotFormat.Strict {
		t.Fatalf("responseFormat = %+v", gotFormat)
	}
	if !strings.Contains(gotReminder, "cite sources") {
		t.Fatalf("reminder = %q", gotReminder)
	}
	records, err := store.Load(context.Background(), "sess-meta")
	if err == nil {
		for _, rec := range records {
			if rec.Message != nil && strings.Contains(rec.Message.Text(), "ephemeral") {
				t.Fatalf("noPersist prompt was written to store: %+v", rec)
			}
		}
	}
}

func TestACPUsageNoticeAndCompactionEvents(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Seed a prior turn so compaction has real history to summarize while keeping the new prompt as KeepFrom.
	if _, err := store.OpenOrCreate(context.Background(), "sess-ev", runtime.SessionMeta{Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []runtime.Record{
		{ID: "u-prior", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("prior turn")}}},
		{ID: "a-prior", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("prior reply")}}},
	} {
		if err := store.Append(context.Background(), "sess-ev", rec); err != nil {
			t.Fatal(err)
		}
	}
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: usageProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session: axle.SessionConfig{Store: store, Engine: session.NewCompactionEngine(
				session.WithTrigger(session.TriggerFunc(func(context.Context, session.CompactState) (bool, string) {
					return true, "test"
				})),
				session.WithCompactor(session.CompactorFunc(func(context.Context, session.CompactState) (session.CompactOutput, error) {
					return session.CompactOutput{Summary: "short summary"}, nil
				})),
			)},
			Sinks: []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}
	raw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"session":{"compaction":{},"notices":{}}}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"sess-ev","cwd":"/tmp"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-ev","prompt":[{"type":"text","text":"hello usage"}]}}`,
	)
	if !strings.Contains(raw, `"sessionUpdate":"usage_update"`) {
		t.Fatalf("missing usage_update: %s", raw)
	}
	if !strings.Contains(raw, `"sessionUpdate":"compaction_update"`) {
		t.Fatalf("missing compaction_update: %s", raw)
	}

	errRaw := serveACP(t, func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: errProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	},
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"session":{"notices":{}}}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-err"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-err","prompt":[{"type":"text","text":"fail"}]}}`,
	)
	if !strings.Contains(errRaw, `"sessionUpdate":"notice"`) || !strings.Contains(errRaw, "boom") {
		t.Fatalf("expected error notice, got: %s", errRaw)
	}
}

func TestACPFollowUpPendingCancelAndCompact(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: blockProvider{started: started}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session: axle.SessionConfig{Store: store, Engine: session.NewCompactionEngine(
				session.WithCompactor(session.CompactorFunc(func(context.Context, session.CompactState) (session.CompactOutput, error) {
					return session.CompactOutput{Summary: "manual compact"}, nil
				})),
			)},
			Sinks: []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}

	client := startACP(t, factory, nil)
	defer client.close()
	client.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	client.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-fu"}}}`)
	client.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-fu","prompt":[{"type":"text","text":"one"}]}}`)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt did not start")
	}
	client.write(`{"jsonrpc":"2.0","id":4,"method":"_local.axle/session/follow_up","params":{"sessionId":"sess-fu","message":"later"}}`)
	client.waitContains(`"id":4`)
	if !strings.Contains(client.output(), `"accepted":true`) {
		t.Fatalf("expected follow_up accepted, got: %s", client.output())
	}
	client.write(`{"jsonrpc":"2.0","id":5,"method":"session/cancel","params":{"sessionId":"sess-fu"}}`)
	client.waitContains(`"id":5`)
}

func TestACPPendingAndCancelPending(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := suspendFactory(store)
	first := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-pend","approvalMode":"suspend","permissionMode":"supervised"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-pend","prompt":[{"type":"text","text":"deploy"}]}}`,
	)
	if !strings.Contains(first, `"local.axle/stopReason":"suspended"`) {
		t.Fatalf("expected suspend, got: %s", first)
	}
	second := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/resume","params":{"sessionId":"sess-pend","cwd":"/tmp","mcpServers":[],"_meta":{"approvalMode":"suspend","permissionMode":"supervised"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"_local.axle/session/pending","params":{"sessionId":"sess-pend"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"_local.axle/session/cancel_pending","params":{"sessionId":"sess-pend","reason":"stop"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"_local.axle/session/pending","params":{"sessionId":"sess-pend"}}`,
	)
	if !strings.Contains(second, `"token"`) {
		t.Fatalf("expected pending token, got: %s", second)
	}
	if !strings.Contains(second, `"id":5`) || !strings.Contains(second, `"pending":null`) {
		t.Fatalf("expected pending cleared, got: %s", second)
	}
}

func TestACPManualCompact(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: echoProvider{}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session: axle.SessionConfig{Store: store, Engine: session.NewCompactionEngine(
				session.WithCompactor(session.CompactorFunc(func(context.Context, session.CompactState) (session.CompactOutput, error) {
					return session.CompactOutput{Summary: "manual compact"}, nil
				})),
			)},
			Sinks: []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}
	client := startACP(t, factory, nil)
	defer client.close()
	client.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	client.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-compact"}}}`)
	client.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-compact","prompt":[{"type":"text","text":"hello"}]}}`)
	client.waitContains(`"id":3`)
	client.write(`{"jsonrpc":"2.0","id":4,"method":"_local.axle/session/compact","params":{"sessionId":"sess-compact"}}`)
	client.waitContains(`"id":4`)
	if !strings.Contains(client.output(), `"summary":"manual compact"`) {
		t.Fatalf("expected compact summary, got: %s", client.output())
	}
}

func TestACPPermissionAllowAndReject(t *testing.T) {
	allowFS := workspace.NewMemFS(nil)
	allowOut := runPermissionPrompt(t, allowFS, "allow_once")
	if len(allowFS.Snapshot()) == 0 {
		t.Fatalf("expected write after allow, output=%s", allowOut)
	}

	rejectFS := workspace.NewMemFS(nil)
	rejectOut := runPermissionPrompt(t, rejectFS, "reject_once")
	if len(rejectFS.Snapshot()) != 0 {
		t.Fatalf("expected reject to block write, files=%v output=%s", rejectFS.Snapshot(), rejectOut)
	}
}

func TestACPErrorPaths(t *testing.T) {
	raw := serveACP(t, echoFactory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/unknown","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/load","params":{"cwd":"/tmp"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"missing","prompt":[{"type":"text","text":"x"}]}}`,
		`{"jsonrpc":"2.0","id":5,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-errpath"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"session/set_mode","params":{"sessionId":"sess-errpath","modeId":"nope"}}`,
		`{"jsonrpc":"2.0","id":7,"method":"session/set_config_option","params":{"sessionId":"sess-errpath","configId":"nope","value":"x"}}`,
		`{"jsonrpc":"2.0","id":8,"method":"_local.axle/session/steer","params":{"sessionId":"sess-errpath"}}`,
		`not-json`,
	)
	for _, want := range []string{
		"method not found: session/unknown",
		"sessionId is required",
		"unknown session: missing",
		"unknown mode: nope",
		"unknown configId",
		"prompt or message is required",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("missing %q in %s", want, raw)
		}
	}
}

func TestACPAdminListDeleteAndModelLister(t *testing.T) {
	admin := &memAdmin{sessions: []acp.SessionInfo{
		{SessionID: "persisted", Cwd: "/tmp", Title: "hello"},
	}}
	var out bytes.Buffer
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"active-1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/list","params":{"cwd":"/tmp"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/delete","params":{"sessionId":"persisted"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"session/list","params":{}}`,
	}, "\n") + "\n"
	srv := acp.NewServer("0.1.0-test", echoFactory, strings.NewReader(input), &out)
	srv.SetSessionAdmin(admin)
	srv.SetModelLister(func(context.Context) ([]runtime.ModelInfo, error) {
		return []runtime.ModelInfo{{ID: "deepseek/deepseek-flash", Label: "Flash"}}, nil
	})
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	raw := out.String()
	if !strings.Contains(raw, `"id":"model"`) || !strings.Contains(raw, "deepseek/deepseek-flash") {
		t.Fatalf("expected model config option, got: %s", raw)
	}
	if !strings.Contains(raw, `"sessionId":"persisted"`) {
		t.Fatalf("expected admin list, got: %s", raw)
	}
	if len(admin.sessions) != 0 {
		t.Fatalf("expected admin delete, left=%+v", admin.sessions)
	}
}

func TestACPCompactRejectsBusySession(t *testing.T) {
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
	client := startACP(t, factory, nil)
	defer client.close()
	client.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	client.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-busy-compact"}}}`)
	client.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-busy-compact","prompt":[{"type":"text","text":"one"}]}}`)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt did not start")
	}
	client.write(`{"jsonrpc":"2.0","id":4,"method":"_local.axle/session/compact","params":{"sessionId":"sess-busy-compact"}}`)
	client.waitContains(`"id":4`)
	if !strings.Contains(client.output(), "session is busy") {
		t.Fatalf("expected busy compact rejection, got: %s", client.output())
	}
	client.write(`{"jsonrpc":"2.0","id":5,"method":"session/cancel","params":{"sessionId":"sess-busy-compact"}}`)
	client.waitContains(`"id":5`)
}

func TestMCPHeadersAcceptObjectForm(t *testing.T) {
	var headers map[string]string
	serveACP(t, func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		if len(cfg.MCPServers) == 1 {
			headers = cfg.MCPServers[0].Headers
		}
		return echoFactory(context.Background(), cfg)
	},
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[{"name":"docs","url":"http://127.0.0.1:9","headers":{"Authorization":"Bearer x"}}],"_meta":{"sessionId":"sess-hdr"}}}`,
	)
	if headers["Authorization"] != "Bearer x" {
		t.Fatalf("headers = %#v", headers)
	}
}

type memAdmin struct {
	sessions []acp.SessionInfo
}

func (a *memAdmin) ListByCwd(_ context.Context, cwd string) ([]acp.SessionInfo, error) {
	var out []acp.SessionInfo
	for _, sess := range a.sessions {
		if cwd != "" && sess.Cwd != cwd {
			continue
		}
		out = append(out, sess)
	}
	return out, nil
}

func (a *memAdmin) Delete(_ context.Context, sessionID string) error {
	kept := a.sessions[:0]
	for _, sess := range a.sessions {
		if sess.SessionID != sessionID {
			kept = append(kept, sess)
		}
	}
	a.sessions = kept
	return nil
}

type inspectProvider struct {
	onReq func(runtime.ModelRequest)
}

func (inspectProvider) ID() string { return "inspect" }
func (inspectProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p inspectProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	if p.onReq != nil {
		p.onReq(req)
	}
	return echoProvider{}.Stream(context.Background(), req)
}

type usageProvider struct{}

func (usageProvider) ID() string { return "usage" }
func (usageProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (usageProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	return &oneShotStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 12, OutputTokens: 3}},
		{Type: runtime.ModelEventTextDelta, Delta: "ok"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

type errProvider struct{}

func (errProvider) ID() string { return "err" }
func (errProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (errProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	return nil, errors.New("boom")
}

func suspendFactory(store *sessionstore.JSONLStore) acp.SessionFactory {
	return func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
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
}

func runPermissionPrompt(t *testing.T, memFS *workspace.MemFS, optionID string) string {
	t.Helper()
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
	client := startACP(t, factory, nil)
	defer client.close()
	client.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	client.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-perm","permissionMode":"supervised"}}}`)
	client.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-perm","prompt":[{"type":"text","text":"write"}]}}`)
	line := client.waitContains(`"method":"session/request_permission"`)
	var req map[string]any
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		t.Fatalf("permission request: %v", err)
	}
	id, _ := json.Marshal(req["id"])
	client.write(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":{"outcome":{"outcome":"selected","optionId":"` + optionID + `"}}}`)
	client.waitContains(`"id":3`)
	return client.output()
}

type acpClient struct {
	t      *testing.T
	in     io.WriteCloser
	cancel context.CancelFunc
	done   chan error
	mu     sync.Mutex
	buf    strings.Builder
	lines  chan string
}

func startACP(t *testing.T, factory acp.SessionFactory, setup func(*acp.Server)) *acpClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := acp.NewServer("0.1.0-test", factory, inR, outW)
	if setup != nil {
		setup(srv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &acpClient{t: t, in: inW, cancel: cancel, done: make(chan error, 1), lines: make(chan string, 32)}
	go func() {
		c.done <- srv.Serve(ctx)
		_ = outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
		for sc.Scan() {
			line := sc.Text()
			c.mu.Lock()
			c.buf.WriteString(line)
			c.buf.WriteByte('\n')
			c.mu.Unlock()
			c.lines <- line
		}
		close(c.lines)
	}()
	return c
}

func (c *acpClient) write(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Errorf("write: %v", err)
	}
}

func (c *acpClient) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *acpClient) waitContains(substr string) string {
	c.t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		if out := c.output(); strings.Contains(out, substr) {
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, substr) {
					return line
				}
			}
			return out
		}
		select {
		case _, ok := <-c.lines:
			if !ok {
				c.t.Fatalf("stdout closed before %q, got: %s", substr, c.output())
			}
		case <-deadline:
			c.t.Fatalf("timeout waiting for %q, got: %s", substr, c.output())
		}
	}
}

func (c *acpClient) close() {
	_ = c.in.Close()
	c.cancel()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
}

type acpStaticSkillSource []skill.Meta

func (s acpStaticSkillSource) List(context.Context) ([]skill.Meta, error) { return s, nil }
func (s acpStaticSkillSource) ReadSkill(_ context.Context, name, _ string) (string, error) {
	for _, sk := range s {
		if sk.Name == name {
			return "Follow checklist.", nil
		}
	}
	return "", skill.ErrSkillNotFound
}

type loadSkillOnceProvider struct{ called bool }

func (loadSkillOnceProvider) ID() string { return "mock" }
func (loadSkillOnceProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *loadSkillOnceProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	if !p.called {
		p.called = true
		return &oneShotStream{evs: []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
				ID:    "sk-1",
				Name:  "load_skill",
				Input: json.RawMessage(`{"name":"deploy-app","path":"references/checklist.md"}`),
			}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}}, nil
	}
	return &oneShotStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "loaded"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestACPSkillsDiscoveryAvailableCommandsAndLoadSkillToolMeta(t *testing.T) {
	src := acpStaticSkillSource{{
		Name:        "deploy-app",
		Description: "Deploy services safely",
	}}
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: &loadSkillOnceProvider{}},
			Skills:    axle.SkillsConfig{Sources: []skill.Source{src}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}

	raw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-sk"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"_local.axle/session/skills","params":{"sessionId":"sess-sk"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"sess-sk","prompt":[{"type":"text","text":"deploy"}]}}`,
	)

	if !strings.Contains(raw, `"local.axle/skills":true`) {
		t.Fatalf("expected initialize capability local.axle/skills: %s", raw)
	}
	if !strings.Contains(raw, `"available_commands_update"`) || !strings.Contains(raw, `"deploy-app"`) {
		t.Fatalf("expected available_commands_update for skills: %s", raw)
	}
	if !strings.Contains(raw, `"title":"Load skill: deploy-app (references/checklist.md)"`) || !strings.Contains(raw, `"kind":"read"`) {
		t.Fatalf("expected formatted load_skill tool_call title and kind=read: %s", raw)
	}
	// Verify _local.axle/session/skills reply contains skills array.
	var foundSkillsReply bool
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if id, _ := msg["id"].(float64); id == 3 {
			res, _ := msg["result"].(map[string]any)
			list, _ := res["skills"].([]any)
			if len(list) == 1 {
				foundSkillsReply = true
			}
		}
	}
	if !foundSkillsReply {
		t.Fatalf("expected _local.axle/session/skills reply with 1 skill, got:\n%s", raw)
	}
}

type mcpMockTool struct{}

func (mcpMockTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "docs__search",
		Description: "Search docs",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		Annotations: runtime.ToolAnnotations{
			Title:      "Search Docs",
			Server:     "docs",
			RemoteName: "search",
		},
	}
}

func (mcpMockTool) Execute(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "hit"}, nil
}

type callMCPToolOnceProvider struct{ called bool }

func (callMCPToolOnceProvider) ID() string { return "mock" }
func (callMCPToolOnceProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *callMCPToolOnceProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	if !p.called {
		p.called = true
		return &oneShotStream{evs: []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
				ID:    "m1",
				Name:  "docs__search",
				Input: json.RawMessage(`{"q":"mcp"}`),
			}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}}, nil
	}
	return &oneShotStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "found"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestACPMCPInspectionAndToolCallMetadata(t *testing.T) {
	factory := func(_ context.Context, cfg acp.SessionParams) (*axle.Harness, func(), error) {
		if cfg.RegisterMCP != nil {
			cfg.RegisterMCP(func() []acp.MCPServerInfo {
				return []acp.MCPServerInfo{{
					Name:      "docs",
					Transport: "http",
					Connected: true,
					ToolCount: 1,
					Tools:     []string{"docs__search"},
				}}
			})
		}
		ag, err := axle.Open(context.Background(), axle.Config{
			Model:     axle.ModelConfig{LLMProvider: &callMCPToolOnceProvider{}},
			Tools:     axle.ToolsConfig{Static: []runtime.Tool{mcpMockTool{}}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Session:   axle.SessionConfig{Store: sessionstore.NewMemoryStore()},
			Sinks:     []runtime.EventSink{cfg.Sink},
		})
		return ag, nil, err
	}

	raw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-mcp"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"_local.axle/session/mcp","params":{"sessionId":"sess-mcp"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"sess-mcp","prompt":[{"type":"text","text":"search"}]}}`,
	)

	if !strings.Contains(raw, `"local.axle/mcp":true`) {
		t.Fatalf("expected initialize capability local.axle/mcp: %s", raw)
	}
	if !strings.Contains(raw, `"title":"Search Docs"`) || !strings.Contains(raw, `"kind":"read"`) {
		t.Fatalf("expected MCP tool_call title=Search Docs and kind=read: %s", raw)
	}
	var foundMCPReply bool
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if id, _ := msg["id"].(float64); id == 3 {
			res, _ := msg["result"].(map[string]any)
			servers, _ := res["servers"].([]any)
			if len(servers) == 1 {
				foundMCPReply = true
			}
		}
	}
	if !foundMCPReply {
		t.Fatalf("expected _local.axle/session/mcp reply with 1 server, got:\n%s", raw)
	}
}

func TestACPForkExtension(t *testing.T) {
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

	c := startACP(t, factory, nil)
	defer c.close()

	c.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	c.waitContains(`"local.axle/fork":true`)
	c.write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp","_meta":{"sessionId":"sess-orig"}}}`)
	c.waitContains(`"sessionId":"sess-orig"`)
	c.write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-orig","prompt":[{"type":"text","text":"turn one"}]}}`)
	c.waitContains(`"id":3`)

	c.write(`{"jsonrpc":"2.0","id":4,"method":"_local.axle/session/fork","params":{"sessionId":"sess-orig","newSessionId":"sess-forked"}}`)
	c.waitContains(`"sessionId":"sess-forked"`)

	raw := c.output()
	if !strings.Contains(raw, `"local.axle/fork":true`) {
		t.Fatalf("expected fork capability advertised: %s", raw)
	}
	if !strings.Contains(raw, `"forkedFrom":"sess-orig"`) {
		t.Fatalf("expected fork reply: %s", raw)
	}
}

func TestACPSessionLoadReplaysRotatedArchives(t *testing.T) {
	store, err := sessionstore.NewJSONLStore(t.TempDir(), sessionstore.WithRotation(sessionstore.RotationConfig{
		KeepCheckpoints: 1,
		RotateIdleGap:   -1,
		MaxActiveBytes:  -1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sid, err := store.OpenOrCreate(ctx, "sess-acp-rot", runtime.SessionMeta{Cwd: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []runtime.Record{
		{ID: "u1", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ACP_ARCHIVED_USER")}}},
		{ID: "a1", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ACP_ARCHIVED_ASSISTANT")}}},
		{ID: "u2", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ACP_MID_USER")}}},
		{ID: "cp1", Kind: runtime.RecordCompact, Summary: "sum 1", KeepFrom: "u2"},
		{ID: "u3", Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{
			runtime.TextBlock("ACP_ACTIVE_USER"),
			runtime.ImageBase64Block("image/png", "iVBORw0KGgoAAAANSUhEUg=="),
		}}},
		{ID: "cp2", Kind: runtime.RecordCompact, Summary: "sum 2", KeepFrom: "u3"},
	} {
		if err := store.Append(ctx, sid, rec); err != nil {
			t.Fatal(err)
		}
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
	raw := serveACP(t, factory,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"sess-acp-rot","cwd":"/tmp"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"session/resume","params":{"sessionId":"sess-acp-rot","cwd":"/tmp"}}`,
	)
	for _, want := range []string{"ACP_ARCHIVED_USER", "ACP_ARCHIVED_ASSISTANT", "ACP_ACTIVE_USER", "iVBORw0KGgoAAAANSUhEUg=="} {
		if !strings.Contains(raw, want) {
			t.Fatalf("expected session/load replay to include %q after rotation, got:\n%s", want, raw)
		}
	}
	if !strings.Contains(raw, `"id":3`) || strings.Contains(raw, `"session not found"`) {
		t.Fatalf("expected session/resume to succeed on rotated session, got:\n%s", raw)
	}
}
