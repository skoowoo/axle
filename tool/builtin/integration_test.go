package builtin_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/tool/dispatch"
	"github.com/skoowoo/axle/workspace"
)

type builtinScriptStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *builtinScriptStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *builtinScriptStream) Close() error { return nil }

type builtinScriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *builtinScriptProvider) ID() string { return "builtin-script" }
func (p *builtinScriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	evs := p.turns[p.idx]
	p.idx++
	return &builtinScriptStream{evs: evs}, nil
}

func TestWorkspaceToolsLoopAndMemFS(t *testing.T) {
	memFS := workspace.NewMemFS(map[string]string{
		"/notes/todo.md": "hello world\n",
	})
	prov := &builtinScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-1",
					Name:  "edit",
					Input: json.RawMessage(`{"path":"/notes/todo.md","old_text":"world","new_text":"axle"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Updated todo.md."},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 100, OutputTokens: 20}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var locations []runtime.Location
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(prov),
		runtime.WithModel("script/mock"),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithTools(builtin.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModePermissive)),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil {
				locations = append(locations, ev.ToolResult.Locations...)
			}
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("replace world with axle")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Steps != 2 {
		t.Fatalf("expected 2 steps, got %d", res.Steps)
	}
	if got := memFS.Snapshot()["/notes/todo.md"]; got != "hello axle\n" {
		t.Fatalf("unexpected file content: %q", got)
	}
	if len(locations) != 1 || locations[0].Path != "/notes/todo.md" || locations[0].Action != "write" {
		t.Fatalf("unexpected locations: %+v", locations)
	}
}

func TestRecallHistoryExposedOnlyAfterCompactionAndReadsOffloadedBlobs(t *testing.T) {
	st, err := store.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Fresh session (no compaction) must NOT expose recall_history tool.
	provFresh := &builtinScriptProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventTextDelta, Delta: "hi"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}},
	}
	agFresh, err := runtime.New(
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(provFresh),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithSessionStore(st),
		runtime.WithToolSources(session.NewRecallToolSource(st)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agFresh.Run(ctx, runtime.RunInput{
		SessionID: "fresh-sess",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hello")},
	}); err != nil {
		t.Fatal(err)
	}
	for _, ts := range provFresh.reqs[0].Tools {
		if ts.Name == "recall_history" {
			t.Fatal("recall_history must NOT be exposed on uncompacted short sessions")
		}
	}

	// 2. Seed a compacted session with an offloaded >16 KiB tool output containing a needle.
	sid, err := st.OpenOrCreate(ctx, "long-sess", runtime.SessionMeta{Cwd: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	secretPayload := strings.Repeat("padding-line\n", 1400) + "SECRET_PORT=9876\n"
	if err := st.Append(ctx, sid, runtime.Record{
		ID:        "rec-tool-secret",
		Kind:      runtime.RecordMessage,
		CreatedAt: time.Now(),
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{{
				Type: runtime.BlockToolResult,
				ToolResult: &runtime.ToolResult{
					ToolCallID: "tc-old",
					Name:       "bash",
					Content:    secretPayload,
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, sid, runtime.Record{
		ID:        "rec-compact-1",
		Kind:      runtime.RecordCompact,
		Summary:   "## Goal & Constraints\n- Earlier build checked.",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	provRecall := &builtinScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "rc1", Name: "recall_history", Input: json.RawMessage(`{"query":"SECRET_PORT"}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "rc2", Name: "recall_history", Input: json.RawMessage(`{"record_id":"rec-tool-sec"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Port is 9876"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	agRecall, err := runtime.New(
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(provRecall),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithSessionStore(st),
		runtime.WithToolSources(session.NewRecallToolSource(st)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agRecall.Run(ctx, runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("what was the secret port?")},
	}); err != nil {
		t.Fatal(err)
	}

	hasRecallTool := false
	for _, ts := range provRecall.reqs[0].Tools {
		if ts.Name == "recall_history" {
			hasRecallTool = true
		}
	}
	if !hasRecallTool {
		t.Fatal("expected recall_history automatically exposed on compacted session")
	}

	var searchOut, fullOut string
	for _, m := range provRecall.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult == nil {
				continue
			}
			switch b.ToolResult.ToolCallID {
			case "rc1":
				searchOut = b.ToolResult.Content
			case "rc2":
				fullOut = b.ToolResult.Content
			}
		}
	}
	if !strings.Contains(searchOut, "rec-tool-secret") || !strings.Contains(searchOut, "SECRET_PORT=9876") {
		t.Fatalf("unexpected recall search output:\n%s", searchOut)
	}
	if !strings.Contains(fullOut, "SECRET_PORT=9876") {
		t.Fatalf("expected full blob-hydrated recall record output, got:\n%s", fullOut)
	}
}
