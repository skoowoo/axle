package runtime_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
)

func TestHistoryProjectionAndOutputTruncator(t *testing.T) {
	big := strings.Repeat("output-line ", 80)
	recs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`)}}}}},
		{ID: "t1", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleTool, Blocks: []runtime.ContentBlock{{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "read", Content: big}}}}},
		// Unknown/legacy record kinds (such as historical "prune" entries) must be ignored cleanly.
		{ID: "legacy", Seq: 4, Kind: runtime.RecordKind("prune")},
		{ID: "u2", Seq: 5, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 2")}}},
	}

	msgs, err := runtime.DefaultHistoryView(context.Background(), recs)
	if err != nil {
		t.Fatalf("DefaultHistoryView: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 projected messages (u1, a1, t1, u2), got %d", len(msgs))
	}
	if msgs[2].Blocks[0].ToolResult.Content != big {
		t.Fatalf("expected tool result preserved verbatim for prompt cache stability, got len=%d", len(msgs[2].Blocks[0].ToolResult.Content))
	}
	if msgs[3].Text() != "turn 2" {
		t.Fatalf("expected u2 kept, got: %q", msgs[3].Text())
	}

	// DefaultOutputTruncator must stay valid UTF-8 on multi-byte CJK output.
	cjk := strings.Repeat("中文日志测试内容", 6000)
	trunc := runtime.DefaultOutputTruncator("bash", cjk)
	if !utf8.ValidString(trunc) {
		t.Fatalf("DefaultOutputTruncator produced invalid UTF-8")
	}
	if !strings.Contains(trunc, "bytes truncated") {
		t.Fatalf("expected truncation marker")
	}

	// agsh-truncated 32 KiB output with marker and [cwd: ...] trailer must not be double-truncated.
	agshClipped := strings.Repeat("a", 24*1024) +
		"\n... [agsh: omitted 15955 bytes (total 48723 bytes, 1410 lines)] ...\n" +
		strings.Repeat("b", 8*1024) +
		"\n[cwd: /Users/example/project]"
	if got := runtime.DefaultOutputTruncator("bash", agshClipped); got != agshClipped {
		t.Fatalf("expected 32 KiB agsh-clipped output to pass through without double truncation (len=%d -> %d)", len(agshClipped), len(got))
	}
}

type recallScriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *recallScriptProvider) ID() string { return "mock" }
func (p *recallScriptProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *recallScriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	evs := p.turns[p.idx]
	p.idx++
	return &recallSliceStream{evs: evs}, nil
}

type recallSliceStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *recallSliceStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *recallSliceStream) Close() error { return nil }

func TestRecallHistoryExposedOnlyAfterCompactionAndReadsOffloadedBlobs(t *testing.T) {
	store, err := session.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Fresh session (no compaction/pruning) must NOT expose recall_history tool.
	provFresh := &recallScriptProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventTextDelta, Delta: "hi"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}},
	}
	agFresh, err := runtime.New(
		runtime.WithLLMProvider(provFresh),
		runtime.WithSessionStore(store),
		runtime.WithToolSources(tool.NewRecallToolSource(store)),
		runtime.WithProjectContext(nil),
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
	sid, err := store.OpenOrCreate(ctx, "long-sess", runtime.SessionMeta{Cwd: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	secretPayload := strings.Repeat("padding-line\n", 1400) + "SECRET_PORT=9876\n"
	if err := store.Append(ctx, sid, runtime.Record{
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
	if err := store.Append(ctx, sid, runtime.Record{
		ID:        "rec-compact-1",
		Kind:      runtime.RecordCompact,
		Summary:   "## Goal & Constraints\n- Earlier build checked.",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	provRecall := &recallScriptProvider{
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
		runtime.WithLLMProvider(provRecall),
		runtime.WithSessionStore(store),
		runtime.WithToolSources(tool.NewRecallToolSource(store)),
		runtime.WithProjectContext(nil),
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
