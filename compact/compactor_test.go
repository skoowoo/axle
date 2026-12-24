package compact_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/skoowoo/axle/compact"
	"github.com/skoowoo/axle/runtime"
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
	comp := &compact.SummaryCompactor{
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
