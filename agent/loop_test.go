package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
)

func TestToolPanicRecoveryAndTimeout(t *testing.T) {
	panicTool := agent.NewFuncTool("boom", "panics", func(context.Context, struct{}) (string, error) {
		panic("kaboom")
	}, agent.FuncToolReadOnly())

	slowTool := agent.NewFuncTool("slow", "hangs", func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}, agent.FuncToolReadOnly())

	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c1", Name: "boom", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c2", Name: "slow", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "handled"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithTools(panicTool, slowTool),
		agent.WithToolTimeout(30*time.Millisecond),
		agent.WithPermissionPolicy(permission.New(permission.ModeBypass)),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("run tools")},
	})
	if err != nil {
		t.Fatalf("Run should recover from tool panic and timeout, got: %v", err)
	}
	if res.Message.Text() != "handled" {
		t.Fatalf("unexpected reply: %q", res.Message.Text())
	}
	var sawPanic, sawTimeout bool
	for _, m := range prov.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil {
				if strings.Contains(b.ToolResult.Content, "panicked: kaboom") {
					sawPanic = true
				}
				if strings.Contains(b.ToolResult.Content, "deadline exceeded") {
					sawTimeout = true
				}
			}
		}
	}
	if !sawPanic || !sawTimeout {
		t.Fatalf("expected both panic and timeout tool errors, got %+v", prov.reqs[1].Messages)
	}
}

func TestDoomLoopAndTokenBudgetGuardrails(t *testing.T) {
	failTool := agent.NewFuncTool("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", errors.New("connection refused")
	}, agent.FuncToolReadOnly())

	makeCall := func(id string) []agent.ModelEvent {
		return []agent.ModelEvent{
			{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: id, Name: "broken", Input: json.RawMessage(`{}`)}},
			{Type: agent.ModelEventDone, StopReason: "tool_use"},
		}
	}
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{makeCall("c1"), makeCall("c2"), makeCall("c3")},
	}
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithTools(failTool),
		agent.WithDoomLoopLimit(2),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("retry")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != "doom_loop" || res.Steps != 2 {
		t.Fatalf("expected doom_loop at step 2, got stopReason=%q steps=%d", res.StopReason, res.Steps)
	}

	// Token budget test.
	prov2 := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "t1", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventUsage, Usage: &agent.Usage{InputTokens: 600, OutputTokens: 500}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "should not reach"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag2, _ := agent.New(
		agent.WithProvider(prov2),
		agent.WithProjectContext(nil),
		agent.WithTools(failTool),
		agent.WithMaxTotalTokens(1000),
		agent.WithDoomLoopLimit(0),
	)
	res2, err := ag2.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("budget")},
	})
	if err != nil {
		t.Fatalf("Run budget: %v", err)
	}
	if res2.StopReason != "token_budget" || res2.Steps != 1 {
		t.Fatalf("expected token_budget after step 1, got stopReason=%q steps=%d", res2.StopReason, res2.Steps)
	}
}

func TestDefaultHistoryViewRepairsDanglingToolCalls(t *testing.T) {
	records := []agent.Record{
		{
			ID:   "r0",
			Kind: agent.RecordMessage,
			// Orphaned tool result at the very start should be dropped.
			Message: &agent.Message{
				Role:   agent.RoleTool,
				Blocks: []agent.ContentBlock{{Type: agent.BlockToolResult, ToolResult: &agent.ToolResult{ToolCallID: "orphan", Content: "stale"}}},
			},
		},
		{
			ID:   "r1",
			Kind: agent.RecordMessage,
			Message: &agent.Message{
				Role:   agent.RoleUser,
				Blocks: []agent.ContentBlock{agent.TextBlock("do work")},
			},
		},
		{
			ID:   "r2",
			Kind: agent.RecordMessage,
			Message: &agent.Message{
				Role: agent.RoleAssistant,
				Blocks: []agent.ContentBlock{
					{Type: agent.BlockToolCall, ToolCall: &agent.ToolCall{ID: "tc-1", Name: "read", Input: json.RawMessage(`{}`)}},
				},
			},
		},
		// Simulates a crash before RoleTool was persisted, followed by a new user message.
		{
			ID:   "r3",
			Kind: agent.RecordMessage,
			Message: &agent.Message{
				Role:   agent.RoleUser,
				Blocks: []agent.ContentBlock{agent.TextBlock("try again")},
			},
		},
	}

	msgs, err := agent.DefaultHistoryView(context.Background(), records)
	if err != nil {
		t.Fatalf("DefaultHistoryView: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 sanitized messages (user, assistant, synthesized tool, user), got %d: %+v", len(msgs), msgs)
	}
	if msgs[2].Role != agent.RoleTool || len(msgs[2].Blocks) != 1 || msgs[2].Blocks[0].ToolResult.ToolCallID != "tc-1" {
		t.Fatalf("expected synthesized tool result for tc-1, got %+v", msgs[2])
	}
}

type overflowErr struct{}

func (overflowErr) Error() string           { return "context overflow" }
func (overflowErr) IsContextOverflow() bool { return true }

type overflowOnceProvider struct {
	calls int
}

func (p *overflowOnceProvider) ID() string { return "ov" }
func (p *overflowOnceProvider) ListModels(context.Context) ([]agent.ModelInfo, error) {
	return nil, nil
}
func (p *overflowOnceProvider) Stream(_ context.Context, _ agent.ModelRequest) (agent.ModelStream, error) {
	p.calls++
	if p.calls == 1 {
		return nil, overflowErr{}
	}
	return &sliceStream{evs: []agent.ModelEvent{
		{Type: agent.ModelEventTextDelta, Delta: "recovered after compact"},
		{Type: agent.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestReactiveContextOverflowCompactsAndRetries(t *testing.T) {
	prov := &overflowOnceProvider{}
	compacted := false
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithCompactor(agent.CompactorFunc(func(_ context.Context, _ agent.CompactState) (agent.CompactOutput, error) {
			compacted = true
			return agent.CompactOutput{Summary: "emergency summary"}, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), agent.RunInput{
		SessionID: "ov-sess",
		Blocks:    []agent.ContentBlock{agent.TextBlock("huge prompt")},
	})
	if err != nil {
		t.Fatalf("expected reactive compaction to recover, got error: %v", err)
	}
	if !compacted || prov.calls != 2 || res.Message.Text() != "recovered after compact" {
		t.Fatalf("compacted=%v calls=%d text=%q", compacted, prov.calls, res.Message.Text())
	}
}

type concurrentCheckProvider struct {
	inFlight atomic.Int32
	maxSeen  atomic.Int32
}

func (p *concurrentCheckProvider) ID() string { return "conc" }
func (p *concurrentCheckProvider) ListModels(context.Context) ([]agent.ModelInfo, error) {
	return nil, nil
}
func (p *concurrentCheckProvider) Stream(_ context.Context, _ agent.ModelRequest) (agent.ModelStream, error) {
	cur := p.inFlight.Add(1)
	for {
		prev := p.maxSeen.Load()
		if cur <= prev || p.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	time.Sleep(25 * time.Millisecond)
	p.inFlight.Add(-1)
	return &sliceStream{evs: []agent.ModelEvent{
		{Type: agent.ModelEventTextDelta, Delta: "ok"},
		{Type: agent.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestSameSessionRunsSerialize(t *testing.T) {
	prov := &concurrentCheckProvider{}
	ag, _ := agent.New(agent.WithProvider(prov), agent.WithProjectContext(nil))

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ag.Run(context.Background(), agent.RunInput{
				SessionID: "shared-sess",
				Blocks:    []agent.ContentBlock{agent.TextBlock("ping")},
			}); err != nil {
				t.Errorf("Run: %v", err)
			}
		}()
	}
	wg.Wait()
	if prov.maxSeen.Load() != 1 {
		t.Fatalf("expected same-session runs to serialize, max concurrent=%d", prov.maxSeen.Load())
	}
}
