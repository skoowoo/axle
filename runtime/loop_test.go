package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/dispatch"
)

type concurrentCheckProvider struct {
	inFlight atomic.Int32
	maxSeen  atomic.Int32
}

func (p *concurrentCheckProvider) ID() string { return "conc" }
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
	ag, err := runtime.New(runtime.WithSessionEngine(compact.NewEngine()), runtime.WithLLMProvider(prov), runtime.WithSessionStore(store.NewEphemeralStore()))
	if err != nil {
		t.Fatal(err)
	}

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

func TestNormalizeModelStopReasonAndRunEndMessage(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "partial"}, {Type: runtime.ModelEventDone, StopReason: "length"}},
		},
	}
	var endEv *runtime.Event
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(prov),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventRunEnd {
				cp := ev
				endEv = &cp
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hello")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopMaxTokens {
		t.Fatalf("expected normalized StopMaxTokens, got %q", res.StopReason)
	}
	if endEv == nil || endEv.StopReason != runtime.StopMaxTokens || endEv.Message == nil || endEv.Message.Text() != "partial" {
		t.Fatalf("unexpected EventRunEnd: %+v", endEv)
	}
}

func TestRunAndStepRemindersPreserveCachePrefixAndLifetimes(t *testing.T) {
	echoTool := testTool{
		spec: runtime.ToolSpec{Name: "ping", Description: "ping tool", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "pong"}, nil
		},
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 20, OutputTokens: 5}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "hi"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 30, OutputTokens: 5}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var runCalls atomic.Int32
	var stepCalls atomic.Int32
	var order []runtime.EventType
	var stepEndMsgs []string
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLLMProvider(prov),
		runtime.WithTools(echoTool),
		runtime.WithPromptComposer(runtime.PromptComposerFunc(func(context.Context, runtime.PromptState) (runtime.SystemPrompt, error) {
			return runtime.SystemPrompt{StaticPrefix: "You are a Go security auditor. Always cite file and line numbers."}, nil
		})),
		runtime.WithRunReminders(runtime.ReminderFunc(func(_ context.Context, _ runtime.ReminderState) (string, error) {
			runCalls.Add(1)
			return "<memory>User prefers concise Chinese.</memory>", nil
		})),
		runtime.WithStepReminders(runtime.ReminderFunc(func(_ context.Context, st runtime.ReminderState) (string, error) {
			stepCalls.Add(1)
			if st.Step == 1 {
				return fmt.Sprintf("<step_notice step=%d>one-shot step 1 notice</step_notice>", st.Step), nil
			}
			return "", nil
		})),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			switch ev.Type {
			case runtime.EventRunStart, runtime.EventStepStart, runtime.EventStepEnd, runtime.EventRunEnd:
				order = append(order, ev.Type)
				if ev.Type == runtime.EventStepEnd && ev.Message != nil {
					stepEndMsgs = append(stepEndMsgs, ev.Message.Text())
				}
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "cache-prefix-test"
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hello")},
		Reminder:  "Limit answer to 2 bullets.",
	}); err != nil {
		t.Fatal(err)
	}

	if len(order) != 6 || order[0] != runtime.EventRunStart || order[len(order)-1] != runtime.EventRunEnd {
		t.Fatalf("unexpected lifecycle event order: %v", order)
	}
	if len(stepEndMsgs) != 2 || stepEndMsgs[1] != "hi" {
		t.Fatalf("unexpected EventStepEnd messages: %v", stepEndMsgs)
	}
	if got := runCalls.Load(); got != 1 {
		t.Fatalf("expected RunReminder called once per run, got %d", got)
	}
	if got := stepCalls.Load(); got != 2 {
		t.Fatalf("expected StepReminder called once per step (2), got %d", got)
	}

	sys0, sys1 := prov.reqs[0].System, prov.reqs[1].System
	if sys0.StaticPrefix != sys1.StaticPrefix || !strings.HasPrefix(sys0.StaticPrefix, "You are a Go security auditor.") {
		t.Fatalf("StaticPrefix drifted or missing: step1=%+v step2=%+v", sys0, sys1)
	}
	if prov.reqs[0].Messages[0].Text() != "hello" || prov.reqs[1].Messages[0].Text() != "hello" {
		t.Fatalf("persisted user message was mutated")
	}

	tail0 := prov.reqs[0].Messages[len(prov.reqs[0].Messages)-1]
	tail1 := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1]
	if !tail0.Ephemeral || !tail1.Ephemeral {
		t.Fatalf("expected ephemeral tail reminders, got tail0=%+v tail1=%+v", tail0, tail1)
	}
	for _, want := range []string{"Limit answer to 2 bullets.", "<memory>User prefers concise Chinese.</memory>", "one-shot step 1 notice"} {
		if !strings.Contains(tail0.Text(), want) {
			t.Fatalf("step 1 reminder missing %q:\n%s", want, tail0.Text())
		}
	}
	for _, want := range []string{"Limit answer to 2 bullets.", "<memory>User prefers concise Chinese.</memory>"} {
		if !strings.Contains(tail1.Text(), want) {
			t.Fatalf("step 2 reminder missing %q:\n%s", want, tail1.Text())
		}
	}
	if strings.Contains(tail1.Text(), "one-shot step 1 notice") {
		t.Fatalf("step 1 transient StepReminder leaked into step 2:\n%s", tail1.Text())
	}

	recs, err := ag.SessionStore().Load(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Message != nil && strings.Contains(r.Message.Text(), "<system-reminder>") {
			t.Fatalf("ephemeral <system-reminder> leaked into persisted session: %+v", r.Message)
		}
	}
}

type recordingPolicy struct {
	events       []string
	continueOnce bool
	continued    bool
}

func (p *recordingPolicy) BeforeStep(_ context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, plan *runtime.StepPlan) (runtime.StopReason, bool) {
	p.events = append(p.events, fmt.Sprintf("before:%d", snap.Step))
	plan.Reminders = append(plan.Reminders, fmt.Sprintf("policy-step=%d", snap.Step))
	return "", false
}

func (p *recordingPolicy) AfterToolBatch(_ context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, out runtime.ToolBatchOutcome) (runtime.StopReason, bool) {
	p.events = append(p.events, fmt.Sprintf("after_tools:%d:calls=%d", snap.Step, out.Stats.Calls))
	return "", false
}

func (p *recordingPolicy) OnFinishCandidate(_ context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl) (bool, error) {
	p.events = append(p.events, fmt.Sprintf("finish_gate:%d", snap.Step))
	if p.continueOnce && !p.continued {
		p.continued = true
		return true, nil
	}
	return false, nil
}

func TestLoopPolicyHooksOrderAndOnFinishCandidateContinue(t *testing.T) {
	echoTool := testTool{
		spec: runtime.ToolSpec{Name: "echo", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "echoed"}, nil
		},
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "echo", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "draft"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "verified"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	pol := &recordingPolicy{continueOnce: true}
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLLMProvider(prov),
		runtime.WithTools(echoTool),
		runtime.WithLoopPolicies(pol),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("go")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 3 || res.Message.Text() != "verified" {
		t.Fatalf("expected 3 steps ending with 'verified', got steps=%d text=%q", res.Steps, res.Message.Text())
	}
	want := []string{"before:1", "after_tools:1:calls=1", "before:2", "finish_gate:2", "before:3", "finish_gate:3"}
	if strings.Join(pol.events, ",") != strings.Join(want, ",") {
		t.Fatalf("policy hook order = %v, want %v", pol.events, want)
	}
}

type fakeOverflowErr struct{}

func (fakeOverflowErr) Error() string           { return "prompt too long" }
func (fakeOverflowErr) IsContextOverflow() bool { return true }

type fakeOverflowProvider struct{ calls int }

func (p *fakeOverflowProvider) ID() string { return "fake-ov" }
func (p *fakeOverflowProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	p.calls++
	if p.calls == 1 {
		return nil, fakeOverflowErr{}
	}
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "retried-ok"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

type fakeSessionEngine struct {
	forceCalls  int
	forceReason string
	asyncCalls  int
}

func (e *fakeSessionEngine) Project(ctx context.Context, records []runtime.Record) ([]runtime.Message, error) {
	return compact.DefaultHistoryView(ctx, records)
}
func (e *fakeSessionEngine) MaybeCompact(_ context.Context, req runtime.SessionCompactRequest) ([]runtime.Record, *runtime.Usage, error) {
	return req.Records, nil, nil
}
func (e *fakeSessionEngine) ForceCompact(ctx context.Context, req runtime.SessionCompactRequest, reason string) ([]runtime.Record, *runtime.Usage, error) {
	e.forceCalls++
	e.forceReason = reason
	recs, err := runtime.AppendRecord(ctx, req.Store, req.SessionID, req.Records, runtime.Record{
		ID:        "compact-1",
		Kind:      runtime.RecordCompact,
		Summary:   "fake summary",
		CreatedAt: time.Now(),
	})
	return recs, &runtime.Usage{InputTokens: 10, OutputTokens: 5}, err
}
func (e *fakeSessionEngine) ScheduleAsync(context.Context, runtime.SessionCompactRequest) {
	e.asyncCalls++
}
func (e *fakeSessionEngine) CancelAsync(string) {}
func (e *fakeSessionEngine) SetAsync(bool)      {}
func (e *fakeSessionEngine) Close() error       { return nil }

// minimalSessionEngine implements only the 3 required methods of runtime.SessionEngine
// (omitting optional runtime.AsyncCompactor and io.Closer).
type minimalSessionEngine struct{}

func (minimalSessionEngine) Project(ctx context.Context, records []runtime.Record) ([]runtime.Message, error) {
	return compact.DefaultHistoryView(ctx, records)
}
func (minimalSessionEngine) MaybeCompact(_ context.Context, req runtime.SessionCompactRequest) ([]runtime.Record, *runtime.Usage, error) {
	return req.Records, nil, nil
}
func (minimalSessionEngine) ForceCompact(_ context.Context, req runtime.SessionCompactRequest, _ string) ([]runtime.Record, *runtime.Usage, error) {
	return req.Records, nil, nil
}

func TestLoopMinimalSessionEngineWithoutOptionalAsyncOrCloser(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventTextDelta, Delta: "minimal-ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}},
	}
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithLLMProvider(prov),
		runtime.WithSessionEngine(minimalSessionEngine{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ag.SetAsyncCompaction(true)
	res, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "minimal-eng",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
	})
	if err != nil || res.Message.Text() != "minimal-ok" {
		t.Fatalf("unexpected run outcome: res=%+v err=%v", res, err)
	}
	if err := ag.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestLoopReactiveOverflowCallsSessionEnginePort(t *testing.T) {
	prov := &fakeOverflowProvider{}
	eng := &fakeSessionEngine{}
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithLLMProvider(prov),
		runtime.WithSessionEngine(eng),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "port-ov",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("huge")},
	})
	if err != nil {
		t.Fatalf("expected reactive overflow retry via SessionEngine port, got %v", err)
	}
	if res.Message.Text() != "retried-ok" || prov.calls != 2 {
		t.Fatalf("unexpected retry outcome: calls=%d text=%q", prov.calls, res.Message.Text())
	}
	if eng.forceCalls != 1 || eng.forceReason != "context_overflow" || eng.asyncCalls != 1 {
		t.Fatalf("unexpected SessionEngine calls: force=%d reason=%q async=%d", eng.forceCalls, eng.forceReason, eng.asyncCalls)
	}
	if res.TotalUsage.Total() != 15 {
		t.Fatalf("expected compaction usage rolled into TotalUsage=15, got %d", res.TotalUsage.Total())
	}
}

func TestCallModelRecordsInterceptorEffectiveModelAndSignatureProvider(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventThoughtDelta, Delta: "reasoning", Signature: "anth-sig-1"},
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(prov),
		runtime.WithModel("deepseek/deepseek-flash"),
		runtime.WithModelInterceptors(func(next runtime.StreamFunc) runtime.StreamFunc {
			return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
				req.Model = "anthropic/claude-opus-4-5"
				return next(ctx, req)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Message.Model != "anthropic/claude-opus-4-5" {
		t.Fatalf("expected Message.Model=%q, got %q", "anthropic/claude-opus-4-5", res.Message.Model)
	}
	var sigProv string
	for _, b := range res.Message.Blocks {
		if b.Type == runtime.BlockThought {
			sigProv = b.SignatureProvider
		}
	}
	if sigProv != "anthropic" {
		t.Fatalf("expected SignatureProvider=%q, got %q", "anthropic", sigProv)
	}
}

type cancellingProvider struct{}

func (cancellingProvider) ID() string { return "cancel" }
func (cancellingProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	return nil, context.Canceled
}

func TestMidStepCancelEmitsStopCancelledWithoutEventError(t *testing.T) {
	var sawError bool
	var endStop runtime.StopReason
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(cancellingProvider{}),
		runtime.WithModel("cancel/test"),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventError {
				sawError = true
			}
			if ev.Type == runtime.EventRunEnd {
				endStop = ev.StopReason
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	})
	if err == nil || res == nil {
		t.Fatalf("expected cancellation error with RunResult, got res=%+v err=%v", res, err)
	}
	if res.StopReason != runtime.StopCancelled || endStop != runtime.StopCancelled {
		t.Fatalf("expected StopCancelled on both RunResult and EventRunEnd, got res=%q ev=%q", res.StopReason, endStop)
	}
	if sawError {
		t.Fatalf("expected no EventError on context.Canceled")
	}
}
