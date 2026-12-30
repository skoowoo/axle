package tool_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/tool/dispatch"
)

type scriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
}

func (p *scriptProvider) ID() string { return "script" }

func (p *scriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	idx := len(p.reqs) - 1
	if idx >= len(p.turns) {
		return &sliceStream{}, nil
	}
	return &sliceStream{evs: p.turns[idx]}, nil
}

type sliceStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *sliceStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}

func (s *sliceStream) Close() error { return nil }

func newSubTestAgent(opts ...runtime.Option) (*runtime.Agent, error) {
	return runtime.New(append([]runtime.Option{
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLoopPolicies(policy.DefaultPolicies()...),
	}, opts...)...)
}

func TestSubAgentToolRunsInIsolatedContext(t *testing.T) {
	subProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "Distilled finding: 3 open issues."}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	subAgent, err := newSubTestAgent(
		runtime.WithLLMProvider(subProv),
		runtime.WithLoopPolicies(policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))...),
		runtime.WithPromptComposer(prompt.Static("Return only concise bullet points.")),
	)
	if err != nil {
		t.Fatal(err)
	}
	researchTool, err := tool.WrapAgent(
		"researcher",
		"Investigate topics in an isolated context",
		subAgent,
		true,
	)
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "sub-1",
					Name:  "researcher",
					Input: json.RawMessage(`{"task":"check open issues"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "Summary delivered."}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	parent, err := newSubTestAgent(
		runtime.WithLLMProvider(parentProv),
		runtime.WithTools(researchTool),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := parent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("delegate research")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 2 || res.Message.Text() != "Summary delivered." {
		t.Fatalf("unexpected parent result: %+v", res)
	}
	foundSub := false
	for _, m := range parentProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && strings.Contains(b.ToolResult.Content, "Distilled finding: 3 open issues.") {
				foundSub = true
			}
		}
	}
	if !foundSub {
		t.Fatalf("parent did not receive subagent distilled result: %+v", parentProv.reqs[1].Messages)
	}
}

type funcToolSource func(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error)

func (f funcToolSource) Tools(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error) {
	return f(ctx, sc)
}

type simpleTool struct {
	spec runtime.ToolSpec
	fn   func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error)
}

func (s simpleTool) Spec() runtime.ToolSpec { return s.spec }
func (s simpleTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	return s.fn(ctx, call)
}

type concurrentScriptProvider struct {
	mu   sync.Mutex
	fn   func(call int, req runtime.ModelRequest) []runtime.ModelEvent
	reqs []runtime.ModelRequest
	idx  int
}

func (p *concurrentScriptProvider) ID() string { return "concurrent-script" }
func (p *concurrentScriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.mu.Lock()
	call := p.idx
	p.idx++
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return &sliceStream{evs: p.fn(call, req)}, nil
}

func TestSubAgentUsageRollupAndParentTokenBudget(t *testing.T) {
	subProv := &concurrentScriptProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "sub done"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 120, OutputTokens: 30}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}
	subAgent, err := newSubTestAgent(
		runtime.WithLLMProvider(subProv),
	)
	if err != nil {
		t.Fatal(err)
	}
	subTool, err := tool.WrapAgent("researcher", "research", subAgent, true)
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &concurrentScriptProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "researcher", Input: json.RawMessage(`{"task":"a"}`)}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "researcher", Input: json.RawMessage(`{"task":"b"}`)}},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 200, OutputTokens: 50}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "final"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 300, OutputTokens: 40}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		},
	}
	parent, err := newSubTestAgent(
		runtime.WithLLMProvider(parentProv),
		runtime.WithTools(subTool),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := parent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("run two subagents")},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Parent: (200+50) + (300+40) = 590; two subagents: 2*(120+30) = 300 -> total 890.
	if got := res.TotalUsage.Total(); got != 890 {
		t.Fatalf("expected rolled-up TotalUsage=890, got %d (%+v)", got, res.TotalUsage)
	}
	// Parent LastInputTokens must stay parent's own last step (300), not subagent's.
	if res.LastInputTokens != 300 {
		t.Fatalf("expected parent LastInputTokens=300, got %d", res.LastInputTokens)
	}

	// Verify parent WithMaxTotalTokens enforces budget across subagent steps live.
	var subCalls atomic.Int32
	loopSubProv := &concurrentScriptProvider{
		fn: func(_ int, _ runtime.ModelRequest) []runtime.ModelEvent {
			n := subCalls.Add(1)
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "t" + string(rune('0'+n)), Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 250, OutputTokens: 50}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		},
	}
	ping := simpleTool{
		spec: runtime.ToolSpec{Name: "ping", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "ping", Content: "pong"}, nil
		},
	}
	budgetSub, err := newSubTestAgent(
		runtime.WithLLMProvider(loopSubProv),
		runtime.WithTools(ping),
		runtime.WithLoopPolicies(policy.WithGuards(policy.MaxSteps(10), policy.RepeatFail(3))...),
	)
	if err != nil {
		t.Fatal(err)
	}
	budgetSubTool, err := tool.WrapAgent("worker", "work", budgetSub, true)
	if err != nil {
		t.Fatal(err)
	}
	budgetParentProv := &concurrentScriptProvider{
		fn: func(call int, _ runtime.ModelRequest) []runtime.ModelEvent {
			if call == 0 {
				return []runtime.ModelEvent{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "w1", Name: "worker", Input: json.RawMessage(`{"task":"loop"}`)}},
					{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 100, OutputTokens: 0}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				}
			}
			t.Errorf("parent should have stopped on token_budget before step 2")
			return []runtime.ModelEvent{{Type: runtime.ModelEventDone, StopReason: "end_turn"}}
		},
	}
	budgetParent, err := newSubTestAgent(
		runtime.WithLLMProvider(budgetParentProv),
		runtime.WithTools(budgetSubTool),
		runtime.WithLoopPolicies(policy.WithGuards(policy.MaxSteps(64), policy.RepeatFail(3), policy.MaxTotalTokens(600))...), // parent=100 + 2 sub steps (300+300)=700 >= 600
	)
	if err != nil {
		t.Fatal(err)
	}
	budgetRes, err := budgetParent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("go")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if budgetRes.StopReason != "token_budget" {
		t.Fatalf("expected parent stop_reason=token_budget, got %q", budgetRes.StopReason)
	}
	if subCalls.Load() != 2 {
		t.Fatalf("expected subagent to stop mid-run after 2 steps when parent budget exceeded, got %d calls", subCalls.Load())
	}
	if budgetRes.TotalUsage.Total() != 700 {
		t.Fatalf("expected combined usage 700, got %d", budgetRes.TotalUsage.Total())
	}
}

func TestSubAgentForwardsEventsAsEventSubAgent(t *testing.T) {
	ping := simpleTool{
		spec: runtime.ToolSpec{Name: "ping", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "ping", Content: "pong"}, nil
		},
	}
	subProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "child-secret-delta"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subAgent, err := newSubTestAgent(
		runtime.WithLLMProvider(subProv),
		runtime.WithTools(ping),
	)
	if err != nil {
		t.Fatal(err)
	}
	subTool, err := tool.WrapAgent("inspector", "inspect", subAgent, true)
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "call-sub-1", Name: "inspector", Input: json.RawMessage(`{"task":"check"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "parent-final"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var mu sync.Mutex
	var events []runtime.Event
	parent, err := newSubTestAgent(
		runtime.WithLLMProvider(parentProv),
		runtime.WithTools(subTool),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := parent.Run(context.Background(), runtime.RunInput{
		SessionID: "parent-sess",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("run")},
	}); err != nil {
		t.Fatal(err)
	}

	var sawSubToolStart, sawSubTextDelta, sawSubRunEnd bool
	for _, ev := range events {
		if ev.Type == runtime.EventTextDelta && ev.Delta == "child-secret-delta" {
			t.Fatalf("child EventTextDelta leaked raw onto parent event stream")
		}
		if ev.Type != runtime.EventSubAgent || ev.SubAgent == nil {
			continue
		}
		if ev.SessionID != "parent-sess" || ev.Step != 1 {
			t.Fatalf("unexpected parent correlation on EventSubAgent: session=%q step=%d", ev.SessionID, ev.Step)
		}
		if ev.SubAgent.Name != "inspector" || ev.SubAgent.ToolCallID != "call-sub-1" {
			t.Fatalf("unexpected SubAgentEvent identity: %+v", ev.SubAgent)
		}
		switch ev.SubAgent.Event.Type {
		case runtime.EventToolStart:
			if ev.SubAgent.Event.ToolCall != nil && ev.SubAgent.Event.ToolCall.Name == "ping" {
				sawSubToolStart = true
			}
		case runtime.EventTextDelta:
			if ev.SubAgent.Event.Delta == "child-secret-delta" {
				sawSubTextDelta = true
			}
		case runtime.EventRunEnd:
			sawSubRunEnd = true
		}
	}
	if !sawSubToolStart || !sawSubTextDelta || !sawSubRunEnd {
		t.Fatalf("missing forwarded subagent events: toolStart=%v textDelta=%v runEnd=%v", sawSubToolStart, sawSubTextDelta, sawSubRunEnd)
	}
}

func TestSubAgentBlocksNestedSubAgentsStructurally(t *testing.T) {
	grandChildProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "should never run"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	grandChild, err := newSubTestAgent(runtime.WithLLMProvider(grandChildProv))
	if err != nil {
		t.Fatal(err)
	}
	nestedStatic, err := tool.WrapAgent("nested_static", "nested", grandChild, true)
	if err != nil {
		t.Fatal(err)
	}
	nestedDynamic, err := tool.WrapAgent("nested_dynamic", "nested", grandChild, true)
	if err != nil {
		t.Fatal(err)
	}

	childProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				// Even if child hallucinates calling the nested subagent tool, it must fail.
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "n1", Name: "nested_static", Input: json.RawMessage(`{"task":"boom"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "handled"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	child, err := newSubTestAgent(
		runtime.WithLLMProvider(childProv),
		runtime.WithTools(nestedStatic),
		runtime.WithToolSources(funcToolSource(func(context.Context, runtime.ToolSourceState) ([]runtime.Tool, error) {
			return []runtime.Tool{nestedDynamic}, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	childTool, err := tool.WrapAgent("child", "child", child, true)
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "child", Input: json.RawMessage(`{"task":"try nesting"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	parent, err := newSubTestAgent(
		runtime.WithLLMProvider(parentProv),
		runtime.WithTools(childTool),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := parent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("delegate")},
	}); err != nil {
		t.Fatal(err)
	}
	// Child model must NEVER see either static or dynamic nested subagent tools in its schema.
	for _, sp := range childProv.reqs[0].Tools {
		if sp.Name == "nested_static" || sp.Name == "nested_dynamic" {
			t.Fatalf("nested subagent tool %q was exposed to child model", sp.Name)
		}
	}
	// Grandchild provider must never have been invoked.
	if len(grandChildProv.reqs) != 0 {
		t.Fatalf("grandchild was invoked %d times", len(grandChildProv.reqs))
	}

	// Direct execution inside a sub-agent context must also be refused.
	subCtx := runtime.WithSubAgentContext(context.Background(), "child", "c1")
	directRes, err := nestedStatic.Execute(subCtx, runtime.ToolCall{
		ID:    "direct-1",
		Name:  "nested_static",
		Input: json.RawMessage(`{"task":"sneak"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !directRes.IsError || !strings.Contains(directRes.Content, "nested sub-agents are not allowed") {
		t.Fatalf("expected nested refusal, got %+v", directRes)
	}
}

func TestSubAgentAutonomousNoApprovalNoInteractiveNoSuspend(t *testing.T) {
	var approverCalls atomic.Int32
	mutTool := simpleTool{
		spec: runtime.ToolSpec{Name: "mutate", ReadOnly: false, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "mutate", Content: "mutated"}, nil
		},
	}
	suspTool := simpleTool{
		spec: runtime.ToolSpec{Name: "async_wait", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, _ runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{}, &runtime.SuspendError{Reason: "waiting for webhook"}
		},
	}
	askTool := builtin.NewAskUserTool(builtin.QuestionPrompterFunc(func(context.Context, builtin.QuestionRequest) (builtin.QuestionAnswer, error) {
		t.Errorf("ask_user must never execute inside subagent")
		return builtin.QuestionAnswer{Freeform: "yes"}, nil
	}))

	childProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "m1", Name: "mutate", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "s1", Name: "async_wait", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "recovered"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	child, err := newSubTestAgent(
		runtime.WithLLMProvider(childProv),
		runtime.WithTools(mutTool, suspTool, askTool),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
		runtime.WithApprover(runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) {
			approverCalls.Add(1)
			return true, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	subTool, err := tool.WrapAgent("auto", "auto", child, true)
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a1", Name: "auto", Input: json.RawMessage(`{"task":"run"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	parent, err := newSubTestAgent(
		runtime.WithLLMProvider(parentProv),
		runtime.WithTools(subTool),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := parent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("run")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != "end_turn" {
		t.Fatalf("expected parent end_turn (never suspended), got %q", res.StopReason)
	}
	if approverCalls.Load() != 0 {
		t.Fatalf("approver must never be invoked inside subagent, got %d calls", approverCalls.Load())
	}
	for _, sp := range childProv.reqs[0].Tools {
		if sp.Name == "ask_user" {
			t.Fatalf("ask_user must be structurally stripped from subagent tools")
		}
	}
	// Verify child received clear non-interactive errors for both PermissionAsk and SuspendError.
	var sawAskDenied, sawSuspendDenied bool
	for _, m := range childProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult == nil || !b.ToolResult.IsError {
				continue
			}
			if b.ToolResult.Name == "mutate" && strings.Contains(b.ToolResult.Content, "without approval") {
				sawAskDenied = true
			}
			if b.ToolResult.Name == "async_wait" && strings.Contains(b.ToolResult.Content, "cannot suspend") {
				sawSuspendDenied = true
			}
		}
	}
	if !sawAskDenied || !sawSuspendDenied {
		t.Fatalf("expected autonomous denial for ask (%v) and suspend (%v)", sawAskDenied, sawSuspendDenied)
	}
}

func TestSubAgentSynthesizesFinalAnswerOnMaxSteps(t *testing.T) {
	ping := simpleTool{
		spec: runtime.ToolSpec{Name: "ping", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "ping", Content: "evidence-42"}, nil
		},
	}

	subProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			// Step 1 (also max step 1): model emits a tool call instead of final text.
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 60, OutputTokens: 15}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			// Forced tool-less synthesis turn: must receive Tools=nil and return distilled findings.
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Synthesized conclusion from evidence-42."},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 80, OutputTokens: 20}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subAgent, err := newSubTestAgent(
		runtime.WithLLMProvider(subProv),
		runtime.WithTools(ping),
		runtime.WithLoopPolicies(policy.WithGuards(policy.MaxSteps(1), policy.RepeatFail(3))...),
	)
	if err != nil {
		t.Fatal(err)
	}
	subTool, err := tool.WrapAgent("worker", "work", subAgent, true)
	if err != nil {
		t.Fatal(err)
	}
	if subTool.Spec().Annotations.Concurrency != runtime.ToolConcurrencyParallel {
		t.Fatalf("expected subagent tool to declare ToolConcurrencyParallel, got %q", subTool.Spec().Annotations.Concurrency)
	}

	parentProv := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "worker", Input: json.RawMessage(`{"task":"gather evidence"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "parent ok"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	parent, err := newSubTestAgent(
		runtime.WithLLMProvider(parentProv),
		runtime.WithTools(subTool),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := parent.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("delegate")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(subProv.reqs) != 2 {
		t.Fatalf("expected 2 subagent model calls (1 tool step + 1 tool-less synthesis), got %d", len(subProv.reqs))
	}
	if len(subProv.reqs[1].Tools) != 0 {
		t.Fatalf("expected synthesis call to disable tools, got %d tools", len(subProv.reqs[1].Tools))
	}
	synthTail := subProv.reqs[1].Messages[len(subProv.reqs[1].Messages)-1].Text()
	if !strings.Contains(synthTail, "Run state: final wrap-up (step limit 1 reached).") {
		t.Fatalf("synthesis reminder missing loop state, got %q", synthTail)
	}
	if !strings.Contains(synthTail, "Step limit reached. Tools are now disabled.") {
		t.Fatalf("synthesis reminder missing wrap-up notice, got %q", synthTail)
	}
	// Verify parent received synthesized partial result instead of empty placeholder.
	var gotSubResult string
	for _, m := range parentProv.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && b.ToolResult.ToolCallID == "c1" {
				gotSubResult = b.ToolResult.Content
			}
		}
	}
	if !strings.Contains(gotSubResult, "[partial result: stop_reason=max_steps]") ||
		!strings.Contains(gotSubResult, "Synthesized conclusion from evidence-42.") {
		t.Fatalf("unexpected synthesized subagent result: %q", gotSubResult)
	}
	// Usage from both subagent calls (75 + 100 = 175) must roll up into parent.
	if res.TotalUsage.Total() != 175 {
		t.Fatalf("expected rolled-up usage 175 including synthesis step, got %d", res.TotalUsage.Total())
	}
}
