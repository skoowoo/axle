package compact_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
)

func TestHistoryProjectionPreservesVerbatimToolOutput(t *testing.T) {
	big := strings.Repeat("output-line ", 80)
	recs := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}}},
		{ID: "a1", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`)}}}}},
		{ID: "t1", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleTool, Blocks: []runtime.ContentBlock{{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "read", Content: big}}}}},
		{ID: "legacy", Seq: 4, Kind: runtime.RecordKind("prune")},
		{ID: "u2", Seq: 5, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 2")}}},
	}

	msgs, err := compact.DefaultHistoryView(context.Background(), recs)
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
}

func TestDefaultHistoryViewRepairsDanglingToolCalls(t *testing.T) {
	records := []runtime.Record{
		{
			ID:   "r0",
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role:   runtime.RoleTool,
				Blocks: []runtime.ContentBlock{{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "orphan", Content: "stale"}}},
			},
		},
		{
			ID:   "r1",
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role:   runtime.RoleUser,
				Blocks: []runtime.ContentBlock{runtime.TextBlock("do work")},
			},
		},
		{
			ID:   "r2",
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleAssistant,
				Blocks: []runtime.ContentBlock{
					{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "tc-1", Name: "read", Input: json.RawMessage(`{}`)}},
				},
			},
		},
		{
			ID:   "r3",
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role:   runtime.RoleUser,
				Blocks: []runtime.ContentBlock{runtime.TextBlock("try again")},
			},
		},
	}

	msgs, err := compact.DefaultHistoryView(context.Background(), records)
	if err != nil {
		t.Fatalf("DefaultHistoryView: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 sanitized messages (user, assistant, synthesized tool, user), got %d: %+v", len(msgs), msgs)
	}
	if msgs[2].Role != runtime.RoleTool || len(msgs[2].Blocks) != 1 || msgs[2].Blocks[0].ToolResult.ToolCallID != "tc-1" {
		t.Fatalf("expected synthesized tool result for tc-1, got %+v", msgs[2])
	}
}
