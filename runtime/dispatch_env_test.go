package runtime

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stepEventsProvider struct {
	steps [][]ModelEvent
	idx   int
}

func (p *stepEventsProvider) ID() string { return "mock" }

func (p *stepEventsProvider) ListModels(context.Context) ([]ModelInfo, error) { return nil, nil }

func (p *stepEventsProvider) Stream(_ context.Context, _ ModelRequest) (ModelStream, error) {
	var evs []ModelEvent
	if p.idx < len(p.steps) {
		evs = p.steps[p.idx]
	}
	p.idx++
	return &stepEventsStream{evs: evs}, nil
}

type stepEventsStream struct {
	evs []ModelEvent
	pos int
}

func (s *stepEventsStream) Next() (ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}

func (s *stepEventsStream) Close() error { return nil }

type dynamicClassifierTool struct {
	name      string
	execFn    func(ctx context.Context, call ToolCall) (ToolResult, error)
	isROCheck func(call ToolCall) bool
}

func (d *dynamicClassifierTool) Spec() ToolSpec {
	return ToolSpec{Name: d.name, Description: "dynamic test tool", ReadOnly: false}
}

func (d *dynamicClassifierTool) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	return d.execFn(ctx, call)
}

func (d *dynamicClassifierTool) IsReadOnlyCall(_ context.Context, call ToolCall) bool {
	if d.isROCheck == nil {
		return false
	}
	return d.isROCheck(call)
}

func TestDispatchToolsWaveConcurrencyAndDynamicReadOnlyClassifier(t *testing.T) {
	var (
		mu       sync.Mutex
		timeline []string
		wave1Hit atomic.Int32
		wave2Hit atomic.Int32
		wave1Go  = make(chan struct{})
		wave2Go  = make(chan struct{})
	)
	record := func(ev string) {
		mu.Lock()
		timeline = append(timeline, ev)
		mu.Unlock()
	}

	dynTool := &dynamicClassifierTool{
		name: "shell",
		isROCheck: func(call ToolCall) bool {
			return strings.Contains(string(call.Input), `"ro":true`)
		},
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			var in struct {
				ID   string `json:"id"`
				Wave int    `json:"wave"`
				RO   bool   `json:"ro"`
			}
			_ = json.Unmarshal(call.Input, &in)
			if in.RO && in.Wave == 1 {
				if wave1Hit.Add(1) == 2 {
					close(wave1Go)
				}
				select {
				case <-wave1Go:
				case <-time.After(2 * time.Second):
					return ToolResult{ToolCallID: call.ID, Name: "shell", Content: "wave1 did not run concurrently", IsError: true}, nil
				}
			}
			if in.RO && in.Wave == 2 {
				if wave2Hit.Add(1) == 2 {
					close(wave2Go)
				}
				select {
				case <-wave2Go:
				case <-time.After(2 * time.Second):
					return ToolResult{ToolCallID: call.ID, Name: "shell", Content: "wave2 did not run concurrently", IsError: true}, nil
				}
			}
			record(in.ID)
			return ToolResult{ToolCallID: call.ID, Name: "shell", Content: "ok:" + in.ID}, nil
		},
	}

	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "c1", Name: "shell", Input: json.RawMessage(`{"id":"r1","wave":1,"ro":true}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "c2", Name: "shell", Input: json.RawMessage(`{"id":"r2","wave":1,"ro":true}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "c3", Name: "shell", Input: json.RawMessage(`{"id":"w1","wave":0,"ro":false}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "c4", Name: "shell", Input: json.RawMessage(`{"id":"r3","wave":2,"ro":true}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "c5", Name: "shell", Input: json.RawMessage(`{"id":"r4","wave":2,"ro":true}`)}},
				{Type: ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: ModelEventTextDelta, Delta: "all done"},
				{Type: ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := New(
		WithLLMProvider(prov),
		WithModel("mock/test"),
		WithTools(dynTool),
		WithPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _ ToolCall, _ ToolSpec) (PermissionDecision, error) {
			return PermissionDecision{Action: PermissionAllow}, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), RunInput{
		Blocks: []ContentBlock{TextBlock("go")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Message.Text() != "all done" {
		t.Fatalf("unexpected final text: %q", res.Message.Text())
	}

	// Verify wave 1 finished before write barrier w1, and w1 finished before wave 2.
	mu.Lock()
	defer mu.Unlock()
	if len(timeline) != 5 || timeline[2] != "w1" {
		t.Fatalf("expected w1 strictly between wave1 and wave2, got timeline=%v", timeline)
	}
}

func TestLoopRepeatFailLimitWarningReminder(t *testing.T) {
	failTool := &dynamicClassifierTool{
		name: "flaky",
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			return ToolResult{ToolCallID: call.ID, Name: "flaky", Content: "boom", IsError: true}, nil
		},
	}

	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "f1", Name: "flaky", Input: json.RawMessage(`{"x":1}`)}},
				{Type: ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "f2", Name: "flaky", Input: json.RawMessage(`{"x":1}`)}},
				{Type: ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: ModelEventTextDelta, Delta: "changed approach"},
				{Type: ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var capturedReqs []ModelRequest
	ag, err := New(
		WithLLMProvider(prov),
		WithModel("mock/test"),
		WithTools(failTool),
		WithRepeatFailLimit(3),
		WithPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _ ToolCall, _ ToolSpec) (PermissionDecision, error) {
			return PermissionDecision{Action: PermissionAllow}, nil
		})),
		WithModelInterceptors(func(next StreamFunc) StreamFunc {
			return func(ctx context.Context, req ModelRequest) (ModelStream, error) {
				capturedReqs = append(capturedReqs, req)
				return next(ctx, req)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), RunInput{
		Blocks: []ContentBlock{TextBlock("try")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != StopEndTurn {
		t.Fatalf("expected StopEndTurn, got %s", res.StopReason)
	}
	if len(capturedReqs) != 3 {
		t.Fatalf("expected 3 model calls, got %d", len(capturedReqs))
	}

	// Step 3 request should carry the repeat-fail warning after 2 identical failures (limit 3).
	lastMsg := capturedReqs[2].Messages[len(capturedReqs[2].Messages)-1]
	if !strings.Contains(lastMsg.Text(), "Failure repetition notice: the exact same failing tool call has failed 2 consecutive times") {
		t.Fatalf("step 3 reminder missing repeat-fail warning:\n%s", lastMsg.Text())
	}
	if got := failureNotice(loopSnapshot{
		Mode:            stepModeNormal,
		RepeatFailCount: 1,
		Budgets:         runBudgets{repeatFailLimit: 3},
	}); got != "" {
		t.Fatalf("expected no repeat-fail warning at 1/3, got %q", got)
	}
}

func TestConsecutiveToolErrorsGentleReminder(t *testing.T) {
	failTool := &dynamicClassifierTool{
		name: "flaky",
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			return ToolResult{ToolCallID: call.ID, Name: "flaky", Content: "still broken", IsError: true}, nil
		},
	}

	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "f1", Name: "flaky", Input: json.RawMessage(`{"x":1}`)}}, {Type: ModelEventDone, StopReason: "tool_use"}},
			{{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "f2", Name: "flaky", Input: json.RawMessage(`{"x":2}`)}}, {Type: ModelEventDone, StopReason: "tool_use"}},
			{{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "f3", Name: "flaky", Input: json.RawMessage(`{"x":3}`)}}, {Type: ModelEventDone, StopReason: "tool_use"}},
			{{Type: ModelEventTextDelta, Delta: "switched approach"}, {Type: ModelEventDone, StopReason: "end_turn"}},
		},
	}

	var capturedReqs []ModelRequest
	ag, err := New(
		WithLLMProvider(prov),
		WithModel("mock/test"),
		WithTools(failTool),
		WithPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _ ToolCall, _ ToolSpec) (PermissionDecision, error) {
			return PermissionDecision{Action: PermissionAllow}, nil
		})),
		WithModelInterceptors(func(next StreamFunc) StreamFunc {
			return func(ctx context.Context, req ModelRequest) (ModelStream, error) {
				capturedReqs = append(capturedReqs, req)
				return next(ctx, req)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), RunInput{Blocks: []ContentBlock{TextBlock("fix")}})
	if err != nil || res.StopReason != StopEndTurn {
		t.Fatalf("expected clean end_turn, got res=%+v err=%v", res, err)
	}
	step4Msg := capturedReqs[3].Messages[len(capturedReqs[3].Messages)-1].Text()
	if !strings.Contains(step4Msg, "Consecutive failure notice: tool calls have failed 3 steps in a row") {
		t.Fatalf("expected consecutive failure reminder on step 4, got:\n%s", step4Msg)
	}
}

func TestCallModelRecordsInterceptorEffectiveModelAndSignatureProvider(t *testing.T) {
	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{
				{Type: ModelEventThoughtDelta, Delta: "reasoning", Signature: "anth-sig-1"},
				{Type: ModelEventTextDelta, Delta: "done"},
				{Type: ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	ag, err := New(
		WithLLMProvider(prov),
		WithModel("deepseek/deepseek-flash"),
		WithModelInterceptors(func(next StreamFunc) StreamFunc {
			return func(ctx context.Context, req ModelRequest) (ModelStream, error) {
				req.Model = "anthropic/claude-opus-4-5"
				return next(ctx, req)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), RunInput{Blocks: []ContentBlock{TextBlock("hi")}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Message.Model != "anthropic/claude-opus-4-5" {
		t.Fatalf("expected Message.Model=%q, got %q", "anthropic/claude-opus-4-5", res.Message.Model)
	}
	var sigProv string
	for _, b := range res.Message.Blocks {
		if b.Type == BlockThought {
			sigProv = b.SignatureProvider
		}
	}
	if sigProv != "anthropic" {
		t.Fatalf("expected SignatureProvider=%q, got %q", "anthropic", sigProv)
	}
}

type cancellingProvider struct{}

func (cancellingProvider) ID() string                                      { return "cancel" }
func (cancellingProvider) ListModels(context.Context) ([]ModelInfo, error) { return nil, nil }
func (cancellingProvider) Stream(ctx context.Context, _ ModelRequest) (ModelStream, error) {
	return nil, context.Canceled
}

func TestMidStepCancelEmitsStopCancelledWithoutEventError(t *testing.T) {
	var sawError bool
	var endStop StopReason
	ag, err := New(
		WithLLMProvider(cancellingProvider{}),
		WithModel("cancel/test"),
		WithEventSinks(EventSinkFunc(func(ev Event) {
			if ev.Type == EventError {
				sawError = true
			}
			if ev.Type == EventRunEnd {
				endStop = ev.StopReason
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), RunInput{
		Blocks: []ContentBlock{TextBlock("hi")},
	})
	if err == nil || res == nil {
		t.Fatalf("expected cancellation error with RunResult, got res=%+v err=%v", res, err)
	}
	if res.StopReason != StopCancelled || endStop != StopCancelled {
		t.Fatalf("expected StopCancelled on both RunResult and EventRunEnd, got res=%q ev=%q", res.StopReason, endStop)
	}
	if sawError {
		t.Fatalf("expected no EventError on context.Canceled")
	}
}

func TestResumeRestoresStepStateInput(t *testing.T) {
	writeTool := &dynamicClassifierTool{
		name: "deploy",
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			return ToolResult{ToolCallID: call.ID, Name: "deploy", Content: "deployed"}, nil
		},
	}
	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "d1", Name: "deploy", Input: json.RawMessage(`{}`)}},
				{Type: ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: ModelEventTextDelta, Delta: "all set"},
				{Type: ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var resumedInput string
	ag, err := New(
		WithLLMProvider(prov),
		WithModel("mock/test"),
		WithTools(writeTool),
		WithApprover(SuspendApprover()),
		WithStepReminders(StepReminderFunc(func(_ context.Context, st ReminderState) (string, error) {
			if len(st.Input) > 0 {
				resumedInput = st.Input[0].Text
			}
			return "", nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	res1, err := ag.Run(context.Background(), RunInput{
		SessionID: "resume-input-sess",
		Blocks:    []ContentBlock{TextBlock("deploy v2")},
	})
	if err != nil || res1.StopReason != StopSuspended || res1.PendingAction == nil {
		t.Fatalf("expected suspend, got res=%+v err=%v", res1, err)
	}

	resumedInput = ""
	approved := true
	res2, err := ag.Resume(context.Background(), ResumeInput{
		SessionID: "resume-input-sess",
		Token:     res1.PendingAction.Token,
		Approved:  &approved,
	})
	if err != nil || res2.StopReason != StopEndTurn {
		t.Fatalf("expected clean resume, got res=%+v err=%v", res2, err)
	}
	if resumedInput != "deploy v2" {
		t.Fatalf("expected Resume StepReminder to receive original user input %q, got %q", "deploy v2", resumedInput)
	}
}

type customSpecTool struct {
	spec   ToolSpec
	execFn func(ctx context.Context, call ToolCall) (ToolResult, error)
}

func (c *customSpecTool) Spec() ToolSpec { return c.spec }
func (c *customSpecTool) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	return c.execFn(ctx, call)
}

func TestDispatchTwoPhaseWaveAndConcurrencyTraits(t *testing.T) {
	// 1. Interactive tool (even with ReadOnly=true) MUST run exclusively (never concurrently).
	var activeInteractive atomic.Int32
	var interactiveRace atomic.Bool
	askTool := &customSpecTool{
		spec: ToolSpec{
			Name:        "ask_user",
			ReadOnly:    true,
			Annotations: ToolAnnotations{Interactive: true},
		},
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			if activeInteractive.Add(1) > 1 {
				interactiveRace.Store(true)
			}
			time.Sleep(25 * time.Millisecond)
			activeInteractive.Add(-1)
			return ToolResult{ToolCallID: call.ID, Name: "ask_user", Content: "answered"}, nil
		},
	}

	// 2. Non-ReadOnly tool with ToolConcurrencyParallel runs Phase 1 approval sequentially
	//    and Phase 2 execution concurrently.
	var activeApprovals atomic.Int32
	var approvalRace atomic.Bool
	var parallelHit atomic.Int32
	parallelGo := make(chan struct{})
	parallelMutTool := &customSpecTool{
		spec: ToolSpec{
			Name:        "net_subagent",
			ReadOnly:    false,
			Annotations: ToolAnnotations{SubAgent: true, Concurrency: ToolConcurrencyParallel},
		},
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			if parallelHit.Add(1) == 2 {
				close(parallelGo)
			}
			select {
			case <-parallelGo:
				return ToolResult{ToolCallID: call.ID, Name: "net_subagent", Content: "parallel-ok"}, nil
			case <-time.After(2 * time.Second):
				return ToolResult{ToolCallID: call.ID, Name: "net_subagent", Content: "did not run in parallel", IsError: true}, nil
			}
		},
	}

	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "a1", Name: "ask_user", Input: json.RawMessage(`{"q":1}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "a2", Name: "ask_user", Input: json.RawMessage(`{"q":2}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "p1", Name: "net_subagent", Input: json.RawMessage(`{"task":"1"}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "p2", Name: "net_subagent", Input: json.RawMessage(`{"task":"2"}`)}},
				{Type: ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: ModelEventTextDelta, Delta: "done"},
				{Type: ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var approvedOrder []string
	ag, err := New(
		WithLLMProvider(prov),
		WithModel("mock/test"),
		WithTools(askTool, parallelMutTool),
		WithPermissionChecker(PermissionCheckerFunc(func(_ context.Context, _ ToolCall, spec ToolSpec) (PermissionDecision, error) {
			if spec.Annotations.Interactive || spec.ReadOnly {
				return PermissionDecision{Action: PermissionAllow}, nil
			}
			return PermissionDecision{Action: PermissionAsk, Reason: "needs approval"}, nil
		})),
		WithApprover(ApproverFunc(func(_ context.Context, call ToolCall, _ string) (bool, error) {
			if activeApprovals.Add(1) > 1 {
				approvalRace.Store(true)
			}
			time.Sleep(15 * time.Millisecond)
			approvedOrder = append(approvedOrder, call.ID)
			activeApprovals.Add(-1)
			return true, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), RunInput{Blocks: []ContentBlock{TextBlock("go")}})
	if err != nil || res.Message.Text() != "done" {
		t.Fatalf("Run failed: res=%+v err=%v", res, err)
	}
	if interactiveRace.Load() {
		t.Fatalf("interactive tools ran concurrently; expected exclusive barrier")
	}
	if approvalRace.Load() {
		t.Fatalf("approver was invoked concurrently during parallel wave; expected sequential Phase 1 admission")
	}
	if len(approvedOrder) != 2 || approvedOrder[0] != "p1" || approvedOrder[1] != "p2" {
		t.Fatalf("expected deterministic sequential approval [p1 p2], got %v", approvedOrder)
	}
}

func TestDispatchExemptsSubAgentAndInteractiveFromSingleToolTimeout(t *testing.T) {
	slowSub := &customSpecTool{
		spec: ToolSpec{
			Name:        "sub",
			ReadOnly:    true,
			Annotations: ToolAnnotations{SubAgent: true, Concurrency: ToolConcurrencyParallel},
		},
		execFn: func(ctx context.Context, call ToolCall) (ToolResult, error) {
			select {
			case <-time.After(60 * time.Millisecond):
				return ToolResult{ToolCallID: call.ID, Name: "sub", Content: "finished"}, nil
			case <-ctx.Done():
				return ToolResult{ToolCallID: call.ID, Name: "sub", Content: ctx.Err().Error(), IsError: true}, nil
			}
		},
	}
	slowRegular := &customSpecTool{
		spec: ToolSpec{Name: "regular", ReadOnly: true},
		execFn: func(ctx context.Context, call ToolCall) (ToolResult, error) {
			select {
			case <-time.After(200 * time.Millisecond):
				return ToolResult{ToolCallID: call.ID, Name: "regular", Content: "too-late"}, nil
			case <-ctx.Done():
				return ToolResult{ToolCallID: call.ID, Name: "regular", Content: ctx.Err().Error(), IsError: true}, nil
			}
		},
	}

	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "s1", Name: "sub", Input: json.RawMessage(`{}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "r1", Name: "regular", Input: json.RawMessage(`{}`)}},
				{Type: ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: ModelEventTextDelta, Delta: "ok"},
				{Type: ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var captured ToolResult
	var regResult ToolResult
	ag, err := New(
		WithLLMProvider(prov),
		WithModel("mock/test"),
		WithTools(slowSub, slowRegular),
		WithToolTimeout(25*time.Millisecond),
		WithEventSinks(EventSinkFunc(func(ev Event) {
			if ev.Type == EventToolEnd && ev.ToolResult != nil {
				switch ev.ToolResult.ToolCallID {
				case "s1":
					captured = *ev.ToolResult
				case "r1":
					regResult = *ev.ToolResult
				}
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), RunInput{Blocks: []ContentBlock{TextBlock("test")}}); err != nil {
		t.Fatal(err)
	}
	if captured.IsError || captured.Content != "finished" {
		t.Fatalf("expected subagent to be exempt from single-call toolTimeout, got %+v", captured)
	}
	if !regResult.IsError || !strings.Contains(regResult.Content, "deadline exceeded") {
		t.Fatalf("expected regular tool to hit toolTimeout, got %+v", regResult)
	}
}

func TestDispatchUnknownConcurrencyFailsClosedAndDefersQueuedToolStart(t *testing.T) {
	// 1. Unknown ToolConcurrency value on a ReadOnly tool must fail closed to Exclusive (serial).
	var activeUnknown atomic.Int32
	var unknownRace atomic.Bool
	unknownTool := &customSpecTool{
		spec: ToolSpec{
			Name:        "typo_tool",
			ReadOnly:    true,
			Annotations: ToolAnnotations{Concurrency: ToolConcurrency("parrallel")},
		},
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			if activeUnknown.Add(1) > 1 {
				unknownRace.Store(true)
			}
			time.Sleep(20 * time.Millisecond)
			activeUnknown.Add(-1)
			return ToolResult{ToolCallID: call.ID, Name: "typo_tool", Content: "ok"}, nil
		},
	}

	// 2. With MaxToolConcurrency=1, at most one queued parallel call may be between EventToolStart and EventToolEnd at a time.
	queuedTool := &customSpecTool{
		spec: ToolSpec{Name: "queued_ro", ReadOnly: true},
		execFn: func(_ context.Context, call ToolCall) (ToolResult, error) {
			time.Sleep(25 * time.Millisecond)
			return ToolResult{ToolCallID: call.ID, Name: "queued_ro", Content: "ok"}, nil
		},
	}

	prov := &stepEventsProvider{
		steps: [][]ModelEvent{
			{
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "u1", Name: "typo_tool", Input: json.RawMessage(`{}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "u2", Name: "typo_tool", Input: json.RawMessage(`{}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "q1", Name: "queued_ro", Input: json.RawMessage(`{}`)}},
				{Type: ModelEventToolCall, ToolCall: &ToolCall{ID: "q2", Name: "queued_ro", Input: json.RawMessage(`{}`)}},
				{Type: ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: ModelEventTextDelta, Delta: "done"},
				{Type: ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var queuedInFlight atomic.Int32
	var queuedOverlap atomic.Bool
	ag, err := New(
		WithLLMProvider(prov),
		WithModel("mock/test"),
		WithTools(unknownTool, queuedTool),
		WithMaxToolConcurrency(1),
		WithEventSinks(EventSinkFunc(func(ev Event) {
			if ev.Type == EventToolStart && ev.ToolCall != nil && ev.ToolCall.Name == "queued_ro" {
				if queuedInFlight.Add(1) > 1 {
					queuedOverlap.Store(true)
				}
			}
			if ev.Type == EventToolEnd && ev.ToolResult != nil && ev.ToolResult.Name == "queued_ro" {
				queuedInFlight.Add(-1)
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), RunInput{Blocks: []ContentBlock{TextBlock("go")}}); err != nil {
		t.Fatal(err)
	}
	if unknownRace.Load() {
		t.Fatalf("expected unknown ToolConcurrency value to fail closed to Exclusive")
	}
	if queuedOverlap.Load() {
		t.Fatalf("expected queued parallel tool to defer EventToolStart until semaphore slot is acquired")
	}
}
