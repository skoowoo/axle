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
	if !strings.Contains(lastMsgText(prov.reqs[0]), "Run state: step 1 of 4 (3 remaining).") {
		t.Fatalf("step 1 missing loop state reminder, got: %q", lastMsgText(prov.reqs[0]))
	}
	if strings.Contains(lastMsgText(prov.reqs[0]), "Last step:") {
		t.Fatalf("step 1 should not include last-step stats, got: %q", lastMsgText(prov.reqs[0]))
	}
	if !strings.Contains(lastMsgText(prov.reqs[1]), "Last step: 1 tool call, 0 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("step 2 missing last-step stats, got: %q", lastMsgText(prov.reqs[1]))
	}
	// StaticPrefix and Tools must stay identical across all 4 steps (cache-hot).
	if prov.reqs[0].System.StaticPrefix != prov.reqs[3].System.StaticPrefix || len(prov.reqs[0].Tools) != len(prov.reqs[3].Tools) {
		t.Fatalf("step budget notice must not mutate StaticPrefix or Tools")
	}
}

func TestLoopStateReminderIgnoresPreviousTurnTools(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "first"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "second"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(peek),
		runtime.WithMaxSteps(8),
	)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "loop-state-turn"
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("first turn")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("second turn")},
	}); err != nil {
		t.Fatal(err)
	}
	got := prov.reqs[2].Messages[len(prov.reqs[2].Messages)-1].Text()
	if strings.Contains(got, "Last step:") {
		t.Fatalf("new turn must not inherit previous last-step stats, got %q", got)
	}
	if !strings.Contains(got, "Run state: step 1 of 8 (7 remaining).") {
		t.Fatalf("new turn missing fresh run state, got %q", got)
	}
}

func TestLoopStateReminderReportsParallelBudget(t *testing.T) {
	readTool := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	writeTool := tool.NewFunc("poke", "exclusive poke", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	})

	t.Run("parallel reads", func(t *testing.T) {
		prov := &scriptProvider{
			turns: [][]runtime.ModelEvent{
				{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b", Name: "peek", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				},
				{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			},
		}
		ag, err := runtime.New(
			runtime.WithLLMProvider(prov),
			runtime.WithProjectContext(nil),
			runtime.WithTools(readTool),
			runtime.WithMaxSteps(8),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ag.Run(context.Background(), runtime.RunInput{
			Blocks: []runtime.ContentBlock{runtime.TextBlock("peek twice")},
		}); err != nil {
			t.Fatal(err)
		}
		got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
		if !strings.Contains(got, "Last step: 2 tool calls, 0 errors, parallel used 2 of 8 budget.") {
			t.Fatalf("parallel last-step reminder = %q", got)
		}
		if prov.reqs[0].System.StaticPrefix != prov.reqs[1].System.StaticPrefix {
			t.Fatal("loop state reminder must not mutate StaticPrefix")
		}
	})

	t.Run("exclusive barrier", func(t *testing.T) {
		prov := &scriptProvider{
			turns: [][]runtime.ModelEvent{
				{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "poke", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b", Name: "poke", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				},
				{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			},
		}
		ag, err := runtime.New(
			runtime.WithLLMProvider(prov),
			runtime.WithProjectContext(nil),
			runtime.WithTools(writeTool),
			runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModePermissive)),
			runtime.WithMaxSteps(8),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ag.Run(context.Background(), runtime.RunInput{
			Blocks: []runtime.ContentBlock{runtime.TextBlock("poke twice")},
		}); err != nil {
			t.Fatal(err)
		}
		got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
		if !strings.Contains(got, "Last step: 2 tool calls, 0 errors, parallel used 1 of 8 budget.") {
			t.Fatalf("serial last-step reminder = %q", got)
		}
	})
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

func TestLoopStateReminderClearsLastStepAfterNoToolFollowUp(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())

	var ag *runtime.Agent
	const sid = "followup-clears-last-step"
	step2Seen := false
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "intermediate"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "final"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	var err error
	ag, err = runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(peek),
		runtime.WithMaxSteps(8),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventStepStart && ev.Step == 2 && !step2Seen {
				step2Seen = true
				ag.FollowUp(sid, runtime.TextBlock("one more thing"))
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("start")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 3 || len(prov.reqs) != 3 {
		t.Fatalf("expected 3 steps/requests, got steps=%d reqs=%d", res.Steps, len(prov.reqs))
	}
	step2Tail := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
	if !strings.Contains(step2Tail, "Last step: 1 tool call, 0 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("step 2 missing last-step stats, got %q", step2Tail)
	}
	step3Tail := prov.reqs[2].Messages[len(prov.reqs[2].Messages)-1].Text()
	if strings.Contains(step3Tail, "Last step:") {
		t.Fatalf("step 3 after no-tool follow-up must clear stale Last step stats, got %q", step3Tail)
	}
}

func TestLoopStateReminderReportsActualAdmittedParallelism(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct {
		Allow bool `json:"allow"`
	}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())

	checker := runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if strings.Contains(string(call.Input), `"allow":true`) {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "blocked"}, nil
	})

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{"allow":false}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b", Name: "peek", Input: json.RawMessage(`{"allow":true}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c", Name: "peek", Input: json.RawMessage(`{"allow":false}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(peek),
		runtime.WithPermissionChecker(checker),
		runtime.WithMaxSteps(8),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("peek three")},
	}); err != nil {
		t.Fatal(err)
	}
	got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
	if !strings.Contains(got, "Last step: 3 tool calls, 2 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("expected actual admitted parallelism 1 of 8, got %q", got)
	}
}

func TestSubAgentWrapUpSkipsStepRemindersAndRetryNotices(t *testing.T) {
	failTool := tool.NewFunc("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", errors.New("boom")
	}, tool.WithReadOnly())

	var stepReminderCalls atomic.Int32
	subProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f1", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f2", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "partial wrap-up"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subAg, err := runtime.New(
		runtime.WithLLMProvider(subProv),
		runtime.WithProjectContext(nil),
		runtime.WithTools(failTool),
		runtime.WithMaxSteps(2),
		runtime.WithRepeatFailLimit(3),
		runtime.WithStepReminders(runtime.StepReminderFunc(func(_ context.Context, st runtime.ReminderState) (string, error) {
			stepReminderCalls.Add(1)
			return "host-step-notice", nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	subCtx := runtime.WithSubAgentContext(context.Background(), "worker", "call-1")
	res, err := subAg.Run(subCtx, runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("try broken")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != runtime.StopMaxSteps {
		t.Fatalf("expected StopMaxSteps, got %q", res.StopReason)
	}
	if len(subProv.reqs) != 3 {
		t.Fatalf("expected 3 sub-agent calls (2 steps + 1 wrap-up), got %d", len(subProv.reqs))
	}
	if got := stepReminderCalls.Load(); got != 2 {
		t.Fatalf("wrap-up must not invoke host StepReminders; expected 2 calls, got %d", got)
	}
	wrapTail := subProv.reqs[2].Messages[len(subProv.reqs[2].Messages)-1].Text()
	for _, want := range []string{
		"Run state: final wrap-up (step limit 2 reached).",
		"Step limit reached. Tools are now disabled.",
	} {
		if !strings.Contains(wrapTail, want) {
			t.Fatalf("wrap-up reminder missing %q:\n%s", want, wrapTail)
		}
	}
	for _, unwanted := range []string{
		"host-step-notice",
		"Failure repetition notice:",
		"Consecutive failure notice:",
		"Step budget notice:",
	} {
		if strings.Contains(wrapTail, unwanted) {
			t.Fatalf("wrap-up reminder must not contain %q:\n%s", unwanted, wrapTail)
		}
	}
}

func TestStopBudgetsRespectExclusivePlusAdditionalStopConditions(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithExclusiveStopConditions(runtime.MaxSteps(10)),
		runtime.WithStopConditions(runtime.MaxSteps(4)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatal(err)
	}
	got := prov.reqs[0].Messages[len(prov.reqs[0].Messages)-1].Text()
	if !strings.Contains(got, "Run state: step 1 of 4 (3 remaining).") {
		t.Fatalf("expected tightest budget 4, got %q", got)
	}
}

type cancelOnSecondCallProvider struct {
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (p *cancelOnSecondCallProvider) ID() string { return "cancel-wrap" }

func (p *cancelOnSecondCallProvider) Stream(ctx context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	if p.calls.Add(1) == 1 {
		return &sliceStream{
			evs: []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
		}, nil
	}
	p.cancel()
	return nil, ctx.Err()
}

func TestSubAgentWrapUpPropagatesContextCancellation(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prov := &cancelOnSecondCallProvider{cancel: cancel}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(peek),
		runtime.WithMaxSteps(1),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(runtime.WithSubAgentContext(ctx, "worker", "sub-1"), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("work")},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got res=%+v err=%v", res, err)
	}
	if res == nil || res.StopReason != runtime.StopCancelled {
		t.Fatalf("expected StopCancelled, got %+v", res)
	}
}
