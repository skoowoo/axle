package session_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

type mockCompactProvider struct {
	lastReq runtime.ModelRequest
}

func (p *mockCompactProvider) ID() string { return "mock" }
func (p *mockCompactProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *mockCompactProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.lastReq = req
	return &compactStream{
		evs: []runtime.ModelEvent{
			{Type: runtime.ModelEventTextDelta, Delta: "Concise summary."},
			{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 500, OutputTokens: 30}},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		},
	}, nil
}

type compactStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *compactStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *compactStream) Close() error { return nil }

func TestSummaryCompactorRespectsInputBudgetAndReportsUsage(t *testing.T) {
	prov := &mockCompactProvider{}
	comp := &session.SummaryCompactor{
		Provider:      prov,
		MaxInputChars: 200,
	}

	records := []runtime.Record{
		{
			ID:   "r1",
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role:   runtime.RoleUser,
				Blocks: []runtime.ContentBlock{runtime.TextBlock(strings.Repeat("old-content ", 40))},
			},
		},
		{
			ID:   "r2",
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleUser,
				Blocks: []runtime.ContentBlock{
					runtime.TextBlock("latest important goal"),
					runtime.ImageBase64Block("image/png", "AAAA"),
				},
			},
		},
	}

	out, err := comp.Compact(context.Background(), runtime.CompactState{
		SessionID:     "s1",
		Model:         "mock/fast",
		ContextWindow: 100_000,
		Records:       records,
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if out.Summary != "Concise summary." {
		t.Fatalf("summary = %q", out.Summary)
	}
	if out.Usage == nil || out.Usage.InputTokens != 500 || out.Usage.OutputTokens != 30 {
		t.Fatalf("expected usage reported, got %+v", out.Usage)
	}
	sent := prov.lastReq.Messages[0].Text()
	if !strings.Contains(sent, "latest important goal") || !strings.Contains(sent, "[attached image/png]") {
		t.Fatalf("expected recent content and image marker in transcript, got:\n%s", sent)
	}
	if !strings.Contains(sent, "Earlier messages omitted") {
		t.Fatalf("expected budget truncation marker, got:\n%s", sent)
	}
}

func TestRollingCompactionPreservesPreviousKeptTailAndSkipsAncientTurns(t *testing.T) {
	prov := &mockCompactProvider{}
	comp := &session.SummaryCompactor{Provider: prov}

	// Simulate physical JSONL log after Compact #1 (which kept u2 verbatim via KeepFrom="u2"):
	//   u1 (already compacted) -> u2 (kept tail) -> Compact#1(KeepFrom="u2") -> u3 (new turn)
	records := []runtime.Record{
		{ID: "u1", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("ancient turn 1")}}},
		{ID: "u2", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("kept tail turn 2")}}},
		{ID: "cp1", Seq: 3, Kind: runtime.RecordCompact, Summary: "## Goal & Constraints\n- Ship rolling checkpoint.", KeepFrom: "u2"},
		{ID: "u3", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("new turn 3")}}},
	}

	if _, err := comp.Compact(context.Background(), runtime.CompactState{
		SessionID:     "s-roll",
		Model:         "mock/fast",
		ContextWindow: 100_000,
		Records:       records,
	}); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	sent := prov.lastReq.Messages[0].Text()
	if strings.Contains(sent, "ancient turn 1") {
		t.Fatalf("already-compacted ancient turn 1 must not be re-summarized:\n%s", sent)
	}
	if !strings.Contains(sent, "[Previous checkpoint]") || !strings.Contains(sent, "Ship rolling checkpoint.") {
		t.Fatalf("expected previous checkpoint included:\n%s", sent)
	}
	if !strings.Contains(sent, "kept tail turn 2") {
		t.Fatalf("expected previous KeepFrom tail (turn 2) included in rolling merge:\n%s", sent)
	}
	if !strings.Contains(sent, "new turn 3") {
		t.Fatalf("expected new turn 3 included in rolling merge:\n%s", sent)
	}
	prompt := prov.lastReq.System.StaticPrefix
	for _, heading := range []string{
		"## User Preferences & Standing Constraints",
		"## Active Goal & Current State",
		"## Key Decisions & Conclusions",
		"## Key Facts, Entities & Artifacts",
		"## Open Items & Pitfalls",
		"## Earlier Topics (Recall Pointers)",
	} {
		if !strings.Contains(prompt, heading) {
			t.Fatalf("default compact prompt missing universal dimension %q", heading)
		}
	}
}

func TestRollingCompactionPreservesPreviousCheckpointWhenOverInputBudget(t *testing.T) {
	prov := &mockCompactProvider{}
	comp := &session.SummaryCompactor{
		Provider:      prov,
		MaxInputChars: 300,
	}

	records := []runtime.Record{
		{ID: "cp1", Seq: 1, Kind: runtime.RecordCompact, Summary: "## User Preferences & Standing Constraints\n- Always reply in Chinese."},
		{ID: "u2", Seq: 2, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock(strings.Repeat("bulky middle turn ", 30))}}},
		{ID: "u3", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("latest short question")}}},
	}

	if _, err := comp.Compact(context.Background(), runtime.CompactState{
		SessionID:     "s-budget",
		Model:         "mock/fast",
		ContextWindow: 100_000,
		Records:       records,
	}); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	sent := prov.lastReq.Messages[0].Text()
	if !strings.Contains(sent, "Always reply in Chinese.") {
		t.Fatalf("expected leading previous checkpoint to survive budget truncation:\n%s", sent)
	}
	if !strings.Contains(sent, "latest short question") {
		t.Fatalf("expected latest turn to be retained:\n%s", sent)
	}
	if !strings.Contains(sent, "Earlier messages omitted") {
		t.Fatalf("expected omission marker between checkpoint and recent turns:\n%s", sent)
	}
}

func TestCompactorTruncatesMultiByteUTF8Cleanly(t *testing.T) {
	prov := &mockCompactProvider{}
	comp := &session.SummaryCompactor{Provider: prov}

	cjkInput, _ := json.Marshal(map[string]string{"text": strings.Repeat("中文参数测试", 400)})
	cjkOutput := strings.Repeat("中文输出内容", 400)
	records := []runtime.Record{
		{
			ID:   "a1",
			Seq:  1,
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleAssistant,
				Blocks: []runtime.ContentBlock{{
					Type: runtime.BlockToolCall,
					ToolCall: &runtime.ToolCall{
						ID:    "tc1",
						Name:  "bash",
						Input: cjkInput,
					},
				}},
			},
		},
		{
			ID:   "t1",
			Seq:  2,
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role: runtime.RoleTool,
				Blocks: []runtime.ContentBlock{{
					Type: runtime.BlockToolResult,
					ToolResult: &runtime.ToolResult{
						ToolCallID: "tc1",
						Name:       "bash",
						Content:    cjkOutput,
					},
				}},
			},
		},
	}

	if _, err := comp.Compact(context.Background(), runtime.CompactState{
		SessionID:     "s-utf8",
		Model:         "mock/fast",
		ContextWindow: 100_000,
		Records:       records,
	}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	sent := prov.lastReq.Messages[0].Text()
	if !utf8.ValidString(sent) {
		t.Fatalf("compactor transcript contains invalid UTF-8 after truncation")
	}
}
