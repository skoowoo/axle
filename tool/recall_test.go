package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
)

func TestRecallHistorySurroundingWindow(t *testing.T) {
	ctx := context.Background()
	store := session.NewMemoryStore()
	sid, err := store.OpenOrCreate(ctx, "s-window", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	records := []runtime.Record{
		{ID: "m0", Seq: 1, Kind: runtime.RecordMeta, CreatedAt: now},
		{ID: "u1", Seq: 2, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Proposal: let us use Redis for sessions")}}},
		{ID: "a1", Seq: 3, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Sure, I can draft a Redis adapter.")}}},
		{ID: "m1", Seq: 4, Kind: runtime.RecordMeta, CreatedAt: now},
		{ID: "u2", Seq: 5, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Actually cancel Redis; use local JSONL instead.")}}},
		{ID: "a2", Seq: 6, Kind: runtime.RecordMessage, CreatedAt: now, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Understood, switching to JSONL.")}}},
	}
	for _, r := range records {
		if err := store.Append(ctx, sid, r); err != nil {
			t.Fatal(err)
		}
	}

	rt := tool.NewRecallTool(store, sid)

	// Default surrounding=1 on a1 should include u1 ([context before]) and u2 ([context after]), skipping RecordMeta.
	res, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "tc1",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"a1"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("recall default window failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "[context before]") ||
		!strings.Contains(res.Content, "Proposal: let us use Redis") ||
		!strings.Contains(res.Content, ">>> [target record]") ||
		!strings.Contains(res.Content, "[context after]") ||
		!strings.Contains(res.Content, "Actually cancel Redis; use local JSONL instead.") {
		t.Fatalf("expected surrounding proposal + rejection window, got:\n%s", res.Content)
	}

	// Explicit surrounding=0 returns only the target record.
	res0, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "tc2",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"a1","surrounding":0}`),
	})
	if err != nil || res0.IsError {
		t.Fatalf("recall surrounding=0 failed: res=%+v err=%v", res0, err)
	}
	if strings.Contains(res0.Content, "[context before]") || strings.Contains(res0.Content, "Actually cancel Redis") {
		t.Fatalf("expected only target record when surrounding=0, got:\n%s", res0.Content)
	}
	if !strings.Contains(res0.Content, "Sure, I can draft a Redis adapter.") {
		t.Fatalf("expected target content, got:\n%s", res0.Content)
	}
}

func TestRecallCueReminderPrecisionAndArchiveScope(t *testing.T) {
	ctx := context.Background()
	rem := tool.NewRecallCueReminder()

	// 1. Fresh uncompacted session must stay silent.
	freshRecs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("check cmd/gateway/retry.go")}}},
	}
	got, err := rem.Remind(ctx, runtime.RunState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("update cmd/gateway/retry.go")},
		Records:   freshRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue on uncompacted session, got %q err=%v", got, err)
	}

	// 2. Compacted session: archived prefix has retry.go & SECRET_PORT=9876 & 数据库分片;
	// active KeepFrom tail has active_visible_file.go.
	compactedRecs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("We fixed backoff bugs in cmd/gateway/retry.go and set SECRET_PORT=9876.")}}},
		{ID: "u2", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("另外关于数据库分片策略，我们决定先按租户路由。")}}},
		{ID: "u3", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("Now editing active_visible_file.go in the live tail.")}}},
		{ID: "cp1", Seq: 4, Kind: runtime.RecordCompact, Summary: "Earlier work compacted.", KeepFrom: "u3"},
	}

	// Mentioning something ONLY in the verbatim active tail must stay silent.
	got, err = rem.Remind(ctx, runtime.RunState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("change active_visible_file.go")},
		Records:   compactedRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue for active-window-only term, got %q err=%v", got, err)
	}

	// Generic chatter must stay silent.
	got, err = rem.Remind(ctx, runtime.RunState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("please check this and continue")},
		Records:   compactedRecs,
	})
	if err != nil || got != "" {
		t.Fatalf("expected silent cue for generic prompt, got %q err=%v", got, err)
	}

	// Mentioning archived file path must surface exact record_id=u1 cue.
	got, err = rem.Remind(ctx, runtime.RunState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("revisit cmd/gateway/retry.go backoff")},
		Records:   compactedRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=u1") || !strings.Contains(got, "cmd/gateway/retry.go") {
		t.Fatalf("expected archived path cue for u1, got %q err=%v", got, err)
	}

	// Mentioning archived CJK topic must surface record_id=u2 cue.
	got, err = rem.Remind(ctx, runtime.RunState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("回头再确认一下数据库分片的方案")},
		Records:   compactedRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=u2") || !strings.Contains(got, "数据库分片") {
		t.Fatalf("expected archived CJK cue for u2, got %q err=%v", got, err)
	}

	// Archived tool outputs with BlobRef must match inline previews without reading disk blobs.
	blobRecs := []runtime.Record{
		{
			ID:   "t-blob",
			Seq:  1,
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleTool,
				Blocks: []runtime.ContentBlock{{
					Type: runtime.BlockToolResult,
					ToolResult: &runtime.ToolResult{
						ToolCallID: "c1",
						Name:       "bash",
						Content:    "build failed in cmd/worker/scheduler.go: missing lock",
						BlobRef:    "deadbeef-nonexistent-disk-blob",
					},
				}},
			},
		},
		{ID: "cp1", Seq: 2, Kind: runtime.RecordCompact, Summary: "Compacted."},
	}
	got, err = rem.Remind(ctx, runtime.RunState{
		SessionID: "s1",
		Input:     []runtime.ContentBlock{runtime.TextBlock("check cmd/worker/scheduler.go")},
		Records:   blobRecs,
	})
	if err != nil || !strings.Contains(got, "record_id=t-blob") {
		t.Fatalf("expected inline preview match without blob IO, got %q err=%v", got, err)
	}
}

func TestRecallHistoryRecordWideByteCapAcrossMultipleBlocks(t *testing.T) {
	ctx := context.Background()
	store := session.NewMemoryStore()
	sid, err := store.OpenOrCreate(ctx, "s-cap", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("A", 10*1024)
	rec := runtime.Record{
		ID:        "t-multi",
		Seq:       1,
		Kind:      runtime.RecordMessage,
		CreatedAt: time.Now(),
		Message: &runtime.Message{
			Role: runtime.RoleTool,
			Blocks: []runtime.ContentBlock{
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "read", Content: chunk}},
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c2", Name: "read", Content: chunk}},
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c3", Name: "read", Content: chunk}},
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c4", Name: "read", Content: chunk}},
			},
		},
	}
	if err := store.Append(ctx, sid, rec); err != nil {
		t.Fatal(err)
	}
	rt := tool.NewRecallTool(store, sid)
	res, err := rt.Execute(ctx, runtime.ToolCall{
		ID:    "rc-cap",
		Name:  "recall_history",
		Input: json.RawMessage(`{"record_id":"t-multi","surrounding":0}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("recall multi-block failed: res=%+v err=%v", res, err)
	}
	// Total payload must stay bounded around 24 KiB (plus small header/truncation line), never 40 KiB.
	if len(res.Content) > 25*1024 {
		t.Fatalf("expected record-wide ~24 KiB cap across multiple blocks, got %d bytes", len(res.Content))
	}
	if !strings.Contains(res.Content, "bytes truncated") {
		t.Fatalf("expected truncation marker on oversized multi-block record")
	}
}
