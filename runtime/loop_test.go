package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

func TestToolPanicRecoveryAndTimeout(t *testing.T) {
	panicTool := tool.NewFunc("boom", "panics", func(context.Context, struct{}) (string, error) {
		panic("kaboom")
	}, tool.WithReadOnly())

	slowTool := tool.NewFunc("slow", "hangs", func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}, tool.WithReadOnly())

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "boom", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "slow", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "handled"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(panicTool, slowTool),
		runtime.WithToolTimeout(30*time.Millisecond),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModePermissive)),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("run tools")},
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

func TestRepeatFailLimitAndTokenBudgetGuardrails(t *testing.T) {
	failTool := tool.NewFunc("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", errors.New("connection refused")
	}, tool.WithReadOnly())

	makeCall := func(id string) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: id, Name: "broken", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{makeCall("c1"), makeCall("c2"), makeCall("c3")},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(failTool),
		runtime.WithRepeatFailLimit(2),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("retry")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != "repeat_fail" || res.Steps != 2 {
		t.Fatalf("expected repeat_fail at step 2, got stopReason=%q steps=%d", res.StopReason, res.Steps)
	}

	// Token budget test.
	prov2 := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "t1", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 600, OutputTokens: 500}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "should not reach"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag2, _ := runtime.New(
		runtime.WithLLMProvider(prov2),
		runtime.WithProjectContext(nil),
		runtime.WithTools(failTool),
		runtime.WithMaxTotalTokens(1000),
		runtime.WithRepeatFailLimit(-1),
	)
	res2, err := ag2.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("budget")},
	})
	if err != nil {
		t.Fatalf("Run budget: %v", err)
	}
	if res2.StopReason != "token_budget" || res2.Steps != 1 {
		t.Fatalf("expected token_budget after step 1, got stopReason=%q steps=%d", res2.StopReason, res2.Steps)
	}

	prov3 := &scriptProvider{
		turns: [][]runtime.ModelEvent{makeCall("z1"), makeCall("z2"), makeCall("z3")},
	}
	ag3, err := runtime.New(
		runtime.WithLLMProvider(prov3),
		runtime.WithProjectContext(nil),
		runtime.WithTools(failTool),
		runtime.WithRepeatFailLimit(0),
		runtime.WithMaxSteps(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	res3, err := ag3.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("retry")},
	})
	if err != nil {
		t.Fatalf("Run zero sugar: %v", err)
	}
	if res3.StopReason != "repeat_fail" || res3.Steps != 3 {
		t.Fatalf("zero WithRepeatFailLimit/WithMaxSteps must keep defaults, got stopReason=%q steps=%d", res3.StopReason, res3.Steps)
	}
}

func TestDefaultHistoryViewRepairsDanglingToolCalls(t *testing.T) {
	records := []runtime.Record{
		{
			ID:   "r0",
			Kind: runtime.RecordMessage,
			// Orphaned tool result at the very start should be dropped.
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
		// Simulates a crash before RoleTool was persisted, followed by a new user message.
		{
			ID:   "r3",
			Kind: runtime.RecordMessage,
			Message: &runtime.Message{
				Role:   runtime.RoleUser,
				Blocks: []runtime.ContentBlock{runtime.TextBlock("try again")},
			},
		},
	}

	msgs, err := runtime.DefaultHistoryView(context.Background(), records)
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

type overflowErr struct{}

func (overflowErr) Error() string           { return "context overflow" }
func (overflowErr) IsContextOverflow() bool { return true }

type overflowOnceProvider struct {
	calls int
}

func (p *overflowOnceProvider) ID() string { return "ov" }
func (p *overflowOnceProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *overflowOnceProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	p.calls++
	if p.calls == 1 {
		return nil, overflowErr{}
	}
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "recovered after compact"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestReactiveContextOverflowCompactsAndRetries(t *testing.T) {
	prov := &overflowOnceProvider{}
	compacted := false
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithCompactor(runtime.CompactorFunc(func(_ context.Context, _ runtime.CompactState) (runtime.CompactOutput, error) {
			compacted = true
			return runtime.CompactOutput{Summary: "emergency summary"}, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "ov-sess",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("huge prompt")},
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
func (p *concurrentCheckProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *concurrentCheckProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	cur := p.inFlight.Add(1)
	for {
		prev := p.maxSeen.Load()
		if cur <= prev || p.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	time.Sleep(25 * time.Millisecond)
	p.inFlight.Add(-1)
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "ok"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestSameSessionRunsSerialize(t *testing.T) {
	prov := &concurrentCheckProvider{}
	ag, _ := runtime.New(runtime.WithLLMProvider(prov), runtime.WithProjectContext(nil))

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ag.Run(context.Background(), runtime.RunInput{
				SessionID: "shared-sess",
				Blocks:    []runtime.ContentBlock{runtime.TextBlock("ping")},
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

func TestMaxStepsWrapUpReminder(t *testing.T) {
	noopTool := tool.NewFunc("noop", "no-op", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "1", Name: "noop", Input: json.RawMessage(`{}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "2", Name: "noop", Input: json.RawMessage(`{}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "3", Name: "noop", Input: json.RawMessage(`{}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "Final wrapped-up review."}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(noopTool),
		runtime.WithMaxSteps(4),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("review")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopEndTurn || res.Steps != 4 {
		t.Fatalf("expected clean wrap-up at step 4, got stop=%q steps=%d", res.StopReason, res.Steps)
	}
	if len(prov.reqs) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(prov.reqs))
	}
	// Step 1 and 2 must have no budget reminder; step 3 gets penultimate notice; step 4 gets final notice.
	lastMsgText := func(req runtime.ModelRequest) string {
		if len(req.Messages) == 0 {
			return ""
		}
		return req.Messages[len(req.Messages)-1].Text()
	}
	if strings.Contains(lastMsgText(prov.reqs[0]), "Step budget notice") || strings.Contains(lastMsgText(prov.reqs[1]), "Step budget notice") {
		t.Fatalf("steps 1-2 should not inject step budget notice")
	}
	if !strings.Contains(lastMsgText(prov.reqs[2]), "step 3 of 4") {
		t.Fatalf("step 3 missing penultimate budget notice, got: %q", lastMsgText(prov.reqs[2]))
	}
	if !strings.Contains(lastMsgText(prov.reqs[3]), "final step (4 of 4)") {
		t.Fatalf("step 4 missing final budget notice, got: %q", lastMsgText(prov.reqs[3]))
	}
	// StaticPrefix and Tools must stay identical across all 4 steps (cache-hot).
	if prov.reqs[0].System.StaticPrefix != prov.reqs[3].System.StaticPrefix || len(prov.reqs[0].Tools) != len(prov.reqs[3].Tools) {
		t.Fatalf("step budget notice must not mutate StaticPrefix or Tools")
	}
}

func TestExclusiveStopConditionsPreserveRepeatFailWarningAndSubAgentTokenBudget(t *testing.T) {
	// 1. RepeatFailLimit inside WithExclusiveStopConditions must still trigger the pre-cutoff warning.
	failTool := tool.NewFunc("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", errors.New("boom")
	}, tool.WithReadOnly())
	makeCall := func(id string) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: id, Name: "broken", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{makeCall("c1"), makeCall("c2"), makeCall("c3")},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(failTool),
		runtime.WithExclusiveStopConditions(append(runtime.DefaultStopConditions(), runtime.MaxTotalTokens(100_000))...),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("run")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopRepeatFail || res.Steps != 3 {
		t.Fatalf("expected StopRepeatFail at step 3, got stopReason=%q steps=%d", res.StopReason, res.Steps)
	}
	if len(prov.reqs) < 3 {
		t.Fatalf("expected 3 requests, got %d", len(prov.reqs))
	}
	thirdTail := prov.reqs[2].Messages[len(prov.reqs[2].Messages)-1].Text()
	if !strings.Contains(thirdTail, "Failure repetition notice") {
		t.Fatalf("expected repeat-fail warning reminder before 3rd attempt, got: %q", thirdTail)
	}

	// 2. MaxTotalTokens inside WithExclusiveStopConditions must enforce live sub-agent token budget.
	ping := tool.NewFunc("ping", "ping", func(context.Context, struct{}) (string, error) {
		return "pong", nil
	}, tool.WithReadOnly())
	subProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "s1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 600, OutputTokens: 100}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "should not reach step 2"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subAg, err := runtime.New(
		runtime.WithLLMProvider(subProv),
		runtime.WithProjectContext(nil),
		runtime.WithTools(ping),
	)
	if err != nil {
		t.Fatal(err)
	}
	subTool, err := tool.WrapAgent("worker", "work", subAg, true)
	if err != nil {
		t.Fatal(err)
	}
	parentProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "worker", Input: json.RawMessage(`{"task":"go"}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 100, OutputTokens: 20}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "parent step 2"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	parentAg, err := runtime.New(
		runtime.WithLLMProvider(parentProv),
		runtime.WithProjectContext(nil),
		runtime.WithTools(subTool),
		runtime.WithExclusiveStopConditions(
			runtime.MaxSteps(10),
			runtime.MaxTotalTokens(500),
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	pRes, err := parentAg.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("delegate")},
	})
	if err != nil {
		t.Fatalf("parent Run: %v", err)
	}
	if pRes.StopReason != runtime.StopTokenBudget {
		t.Fatalf("expected parent StopTokenBudget, got %q", pRes.StopReason)
	}
	if len(subProv.reqs) != 1 {
		t.Fatalf("expected sub-agent to stop live after 1 step once parent token budget was exceeded, got %d requests", len(subProv.reqs))
	}
}

func TestSetAsyncCompactionConcurrentSafe(t *testing.T) {
	ag, err := runtime.New(
		runtime.WithLLMProvider(&concurrentCheckProvider{}),
		runtime.WithProjectContext(nil),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			ag.SetAsyncCompaction(i%2 == 0)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			_, _ = ag.Run(context.Background(), runtime.RunInput{
				Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
			})
		}
	}()
	wg.Wait()
}
