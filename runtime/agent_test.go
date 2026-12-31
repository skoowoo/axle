package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool/dispatch"
)

type scriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *scriptProvider) ID() string { return "script" }

func (p *scriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &sliceStream{evs: evs}, nil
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

type testTool struct {
	spec runtime.ToolSpec
	fn   func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error)
}

func (t testTool) Spec() runtime.ToolSpec { return t.spec }
func (t testTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	return t.fn(ctx, call)
}

type flakyRetryProvider struct {
	attempts int
}

func (p *flakyRetryProvider) ID() string { return "flaky" }
func (p *flakyRetryProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	p.attempts++
	if p.attempts == 1 {
		return nil, errors.New("429 rate limited")
	}
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "recovered"},
		{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 50, OutputTokens: 10}},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestNewDefaultsSessionStoreAndEngine(t *testing.T) {
	if _, err := runtime.New(); err == nil || !strings.Contains(err.Error(), "provider is required") {
		t.Fatalf("expected provider required, got %v", err)
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventTextDelta, Delta: "first reply"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "second reply"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	ag, err := runtime.New(runtime.WithLLMProvider(prov))
	if err != nil {
		t.Fatalf("expected bare runtime.New with only LLMProvider to succeed, got %v", err)
	}
	if _, ok := ag.SessionStore().(*runtime.EphemeralStore); !ok {
		t.Fatalf("expected default SessionStore to be *runtime.EphemeralStore, got %T", ag.SessionStore())
	}
	if ag.SessionEngine() == nil {
		t.Fatal("expected default SessionEngine to be non-nil")
	}

	// Verify default pass-through engine projects multi-turn history across runs.
	res1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "bare-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 1")},
	})
	if err != nil || res1.Message.Text() != "first reply" {
		t.Fatalf("turn 1 = (%+v, %v)", res1, err)
	}
	res2, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "bare-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 2")},
	})
	if err != nil || res2.Message.Text() != "second reply" {
		t.Fatalf("turn 2 = (%+v, %v)", res2, err)
	}
	if len(prov.reqs) != 2 || len(prov.reqs[1].Messages) != 3 {
		t.Fatalf("expected 3 projected messages on turn 2 (u1, a1, u2), got reqs=%d msgs=%d", len(prov.reqs), len(prov.reqs[1].Messages))
	}

	if _, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(testTool{spec: runtime.ToolSpec{Name: "ping", ReadOnly: true}}),
	); err == nil || !strings.Contains(err.Error(), "tool dispatcher is required") {
		t.Fatalf("expected tool dispatcher required, got %v", err)
	}
}

func TestProjectRecordsWindowAndToolSanitization(t *testing.T) {
	records := []runtime.Record{
		{ID: "u0", Seq: 1, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("old")}}},
		{ID: "c1", Seq: 2, Kind: runtime.RecordCompact, Summary: "compacted summary", KeepFrom: "u1"},
		{ID: "u1", Seq: 3, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("kept")}}},
		{ID: "a1", Seq: 4, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "tc-1", Name: "read", Input: json.RawMessage(`{}`)}}}}},
		{ID: "u2", Seq: 5, Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("next")}}},
	}
	msgs := runtime.ProjectRecords(records)
	if len(msgs) != 5 {
		t.Fatalf("expected 5 projected messages (checkpoint, u1, a1, synthesized tool, u2), got %d: %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Text(), "compacted summary") {
		t.Fatalf("expected checkpoint message first, got %q", msgs[0].Text())
	}
	if msgs[3].Role != runtime.RoleTool || msgs[3].Blocks[0].ToolResult.ToolCallID != "tc-1" {
		t.Fatalf("expected synthesized tool result for dangling call tc-1, got %+v", msgs[3])
	}
}

func TestRunNoPersistDefaultsToEphemeralStore(t *testing.T) {
	st := runtime.NewEphemeralStore()
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventTextDelta, Delta: "ephemeral ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithSessionStore(st),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "no-persist-id",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
		NoPersist: true,
	})
	if err != nil {
		t.Fatalf("expected NoPersist without SessionStore to use ephemeral store, got %v", err)
	}
	if res.Message.Text() != "ephemeral ok" {
		t.Fatalf("unexpected text %q", res.Message.Text())
	}
	if recs, err := st.Load(context.Background(), "no-persist-id"); err != nil || len(recs) != 0 {
		t.Fatalf("NoPersist must not write to agent's configured store, got recs=%d err=%v", len(recs), err)
	}
}

func TestEphemeralStoreDelete(t *testing.T) {
	ctx := context.Background()
	st := runtime.NewEphemeralStore()

	if err := st.Delete("  "); err == nil {
		t.Fatal("expected error for empty session id")
	}
	if err := st.Delete("missing"); !errors.Is(err, fs.ErrNotExist) || !os.IsNotExist(err) {
		t.Fatalf("expected fs.ErrNotExist/os.IsNotExist for missing session, got %v", err)
	}

	sid, err := st.OpenOrCreate(ctx, "s-del", runtime.SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, sid, runtime.Record{
		ID:      "c1",
		Seq:     1,
		Kind:    runtime.RecordCompact,
		Summary: "summary",
	}); err != nil {
		t.Fatal(err)
	}
	if compacted, err := st.HasCompactedHistory(ctx, sid); err != nil || !compacted {
		t.Fatalf("HasCompactedHistory before delete = (%v, %v), want (true, nil)", compacted, err)
	}
	if err := st.Delete(sid); err != nil {
		t.Fatalf("Delete(%q): %v", sid, err)
	}
	if recs, err := st.Load(ctx, sid); err != nil || len(recs) != 0 {
		t.Fatalf("Load after delete = (%d, %v), want (0, nil)", len(recs), err)
	}
	if compacted, err := st.HasCompactedHistory(ctx, sid); err != nil || compacted {
		t.Fatalf("HasCompactedHistory after delete = (%v, %v), want (false, nil)", compacted, err)
	}
	if err := st.Delete(sid); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("second Delete(%q) = %v, want fs.ErrNotExist", sid, err)
	}
}

func TestEventRunIDRetryStatusAndNoStreamingNoise(t *testing.T) {
	var events []runtime.Event
	ag, err := runtime.New(
		runtime.WithSessionStore(runtime.NewEphemeralStore()),
		runtime.WithLLMProvider(&flakyRetryProvider{}),
		runtime.WithRetryPolicy(runtime.RetryPolicyFunc(func(attempt int, err error) runtime.RetryDecision {
			return runtime.RetryDecision{Retry: attempt == 0, Delay: time.Millisecond}
		})),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			events = append(events, ev)
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
		Meta:   map[string]any{"trace": "t1"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.RunID == "" {
		t.Fatal("expected non-empty RunResult.RunID")
	}

	var sawRetryStatus, sawStepEnd, sawUsage bool
	for _, ev := range events {
		if ev.RunID != res.RunID {
			t.Fatalf("event %s had RunID=%q, want %q", ev.Type, ev.RunID, res.RunID)
		}
		if ev.Type == runtime.EventStatus {
			if ev.Status == "streaming" {
				t.Fatalf("unexpected noisy EventStatus streaming event: %+v", ev)
			}
			if strings.Contains(ev.Status, "retrying") {
				sawRetryStatus = true
			}
		}
		if ev.Type == runtime.EventStepEnd {
			sawStepEnd = true
		}
		if ev.Type == runtime.EventUsage {
			sawUsage = true
		}
	}
	if !sawRetryStatus || !sawStepEnd || !sawUsage {
		t.Fatalf("expected retry status (%v), step end (%v), and usage (%v)", sawRetryStatus, sawStepEnd, sawUsage)
	}
}

func TestEventEmitDoesNotBlockAcrossConcurrentSessions(t *testing.T) {
	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	doneB := make(chan struct{})

	ag, err := runtime.New(
		runtime.WithSessionStore(runtime.NewEphemeralStore()),
		runtime.WithLLMProvider(&scriptProvider{
			turns: [][]runtime.ModelEvent{
				{{Type: runtime.ModelEventTextDelta, Delta: "a"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
				{{Type: runtime.ModelEventTextDelta, Delta: "b"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			},
		}),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.SessionID == "sess-a" && ev.Type == runtime.EventRunStart {
				close(startedA)
				<-releaseA
			}
			if ev.SessionID == "sess-b" && ev.Type == runtime.EventRunEnd {
				close(doneB)
			}
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	doneA := make(chan error, 1)
	go func() {
		_, err := ag.Run(context.Background(), runtime.RunInput{
			SessionID: "sess-a",
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("slow")},
		})
		doneA <- err
	}()
	<-startedA

	// Session B must finish completely while Session A's sink is still blocked.
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "sess-b",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("fast")},
	}); err != nil {
		t.Fatalf("sess-b Run: %v", err)
	}
	select {
	case <-doneB:
	case <-time.After(time.Second):
		t.Fatal("sess-b was blocked by sess-a's EventSink")
	}
	close(releaseA)
	if err := <-doneA; err != nil {
		t.Fatalf("sess-a Run: %v", err)
	}
}

type classifiedTestErr struct {
	kind      runtime.ErrorKind
	retryable bool
	msg       string
}

func (e classifiedTestErr) Error() string                { return e.msg }
func (e classifiedTestErr) ErrorKind() runtime.ErrorKind { return e.kind }
func (e classifiedTestErr) Retryable() bool              { return e.retryable }

type failingProvider struct{ err error }

func (p failingProvider) ID() string { return "failing" }
func (p failingProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	return nil, p.err
}

func TestPerRunSinkApproverRunInfoAndClassifiedError(t *testing.T) {
	var seenInfo runtime.RunInfo
	var seenOK bool
	var seenApprover runtime.Approver
	inspectTool := testTool{
		spec: runtime.ToolSpec{Name: "inspect_ctx", Description: "Inspect RunInfo", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			seenInfo, seenOK = runtime.RunInfoFromContext(ctx)
			seenApprover, _ = runtime.RunApproverFromContext(ctx)
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "ok"}, nil
		},
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "inspect_ctx", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "interactive-ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "inspect_ctx", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "pulse-ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := runtime.New(
		runtime.WithSessionStore(runtime.NewEphemeralStore()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLLMProvider(prov),
		runtime.WithTools(inspectTool),
		runtime.WithApprover(runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) {
			return true, nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Interactive turn with per-run Sink receives events & RunInfoFromContext sees RunID/SessionID/Meta.
	var run1Events []runtime.Event
	res1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-runinfo",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("run 1")},
		Meta:      map[string]any{"channel": "desktop"},
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			run1Events = append(run1Events, ev)
		}),
	})
	if err != nil || res1.StopReason != runtime.StopEndTurn {
		t.Fatalf("run 1 failed: res=%+v err=%v", res1, err)
	}
	if !seenOK || seenInfo.RunID != res1.RunID || seenInfo.SessionID != "s-runinfo" || seenInfo.Meta["channel"] != "desktop" {
		t.Fatalf("unexpected RunInfoFromContext: ok=%v info=%+v", seenOK, seenInfo)
	}
	if len(run1Events) == 0 {
		t.Fatal("expected per-run Sink to receive events")
	}

	// 2. Per-run Approver & Sink override stay isolated from run 1.
	prevRun1Count := len(run1Events)
	var run2Events []runtime.Event
	res2, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-runinfo",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("pulse")},
		Approver:  runtime.DenyApprover(),
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			run2Events = append(run2Events, ev)
		}),
	})
	if err != nil || res2.StopReason != runtime.StopEndTurn {
		t.Fatalf("run 2 failed: res=%+v err=%v", res2, err)
	}
	if len(run1Events) != prevRun1Count {
		t.Fatalf("run 1 Sink leaked into run 2: before=%d after=%d", prevRun1Count, len(run1Events))
	}
	if len(run2Events) == 0 {
		t.Fatal("expected run 2 Sink to receive events")
	}
	if allowed, aerr := seenApprover.Approve(context.Background(), runtime.ToolCall{Name: "x"}, "reason"); aerr != nil || allowed {
		t.Fatalf("expected DenyApprover on run 2 context, got allowed=%v err=%v", allowed, aerr)
	}

	// 3. SetLLMProvider swaps LLM provider hot and EventError emits typed ErrorKind & Retryable.
	ag.SetLLMProvider(failingProvider{err: classifiedTestErr{kind: runtime.ErrKindAuth, retryable: false, msg: "invalid token"}})
	var errEv *runtime.Event
	res3, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-err",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("fail")},
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventError {
				cp := ev
				errEv = &cp
			}
		}),
	})
	if err == nil || res3.StopReason != runtime.StopError {
		t.Fatalf("expected auth error failure, got res=%+v err=%v", res3, err)
	}
	if errEv == nil || errEv.ErrorKind != runtime.ErrKindAuth || errEv.Retryable {
		t.Fatalf("expected typed ErrorKind=auth Retryable=false on EventError, got %+v", errEv)
	}
}

func TestReasoningEffortNormalizationAndDefault(t *testing.T) {
	wantLevels := []runtime.ReasoningEffort{
		runtime.ReasoningNone,
		runtime.ReasoningLow,
		runtime.ReasoningMedium,
		runtime.ReasoningHigh,
		runtime.ReasoningMax,
	}
	gotLevels := runtime.ReasoningEfforts()
	if len(gotLevels) != len(wantLevels) {
		t.Fatalf("ReasoningEfforts() = %v, want %v", gotLevels, wantLevels)
	}
	for i := range wantLevels {
		if gotLevels[i] != wantLevels[i] {
			t.Fatalf("ReasoningEfforts()[%d] = %q, want %q", i, gotLevels[i], wantLevels[i])
		}
		if parsed, ok := runtime.ParseReasoningEffort(" " + strings.ToUpper(string(wantLevels[i])) + " "); !ok || parsed != wantLevels[i] {
			t.Fatalf("ParseReasoningEffort(%q) = (%q, %v)", wantLevels[i], parsed, ok)
		}
	}
	for _, bad := range []string{"", "default", "off", "minimal", "xhigh", "turbo"} {
		if _, ok := runtime.ParseReasoningEffort(bad); ok {
			t.Fatalf("expected ParseReasoningEffort(%q) to fail", bad)
		}
		if norm := runtime.NormalizeReasoningEffort(runtime.ReasoningEffort(bad)); norm != runtime.ReasoningMedium {
			t.Fatalf("NormalizeReasoningEffort(%q) = %q, want medium", bad, norm)
		}
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "a"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "b"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "c"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(runtime.WithLLMProvider(prov), runtime.WithSessionStore(runtime.NewEphemeralStore()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("1")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("2")}, Reasoning: runtime.ReasoningNone}); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("3")}, Reasoning: runtime.ReasoningMax}); err != nil {
		t.Fatal(err)
	}
	wantSeen := []runtime.ReasoningEffort{runtime.ReasoningMedium, runtime.ReasoningNone, runtime.ReasoningMax}
	if len(prov.reqs) != len(wantSeen) {
		t.Fatalf("reqs = %d, want %d", len(prov.reqs), len(wantSeen))
	}
	for i := range wantSeen {
		if prov.reqs[i].Reasoning != wantSeen[i] {
			t.Fatalf("req[%d].Reasoning = %q, want %q", i, prov.reqs[i].Reasoning, wantSeen[i])
		}
	}
}

func TestZeroDefaultLimitsAndContextWindowReset(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(runtime.WithLLMProvider(prov), runtime.WithSessionStore(runtime.NewEphemeralStore()))
	if err != nil {
		t.Fatal(err)
	}
	if got := ag.ContextWindow(); got != 0 {
		t.Fatalf("default ContextWindow = %d, want 0", got)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatal(err)
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("reqs = %d, want 1", len(prov.reqs))
	}
	if prov.reqs[0].MaxTokens != 0 {
		t.Fatalf("default ModelRequest.MaxTokens = %d, want 0", prov.reqs[0].MaxTokens)
	}

	ag.SetContextWindow(128_000)
	if got := ag.ContextWindow(); got != 128_000 {
		t.Fatalf("ContextWindow after set = %d, want 128000", got)
	}
	ag.SetContextWindow(0)
	if got := ag.ContextWindow(); got != 0 {
		t.Fatalf("ContextWindow after reset to 0 = %d, want 0", got)
	}
	ag.SetContextWindow(-100)
	if got := ag.ContextWindow(); got != 0 {
		t.Fatalf("ContextWindow after negative set = %d, want 0", got)
	}
}

func TestRunApproverFromContextUsesEffectiveApprover(t *testing.T) {
	defaultApprover := runtime.DenyApprover()
	override := runtime.SuspendApprover()
	var sawDefault, sawOverride bool

	prov := &scriptProvider{turns: [][]runtime.ModelEvent{
		{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		},
		{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		},
	}}
	ag, err := runtime.New(
		runtime.WithSessionStore(runtime.NewEphemeralStore()),
		runtime.WithLLMProvider(prov),
		runtime.WithModel("script/mock"),
		runtime.WithApprover(defaultApprover),
		runtime.WithModelInterceptors(func(next runtime.StreamFunc) runtime.StreamFunc {
			return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
				ap, ok := runtime.RunApproverFromContext(ctx)
				if !ok {
					t.Fatal("expected effective Approver on run context")
				}
				if runtime.IsSuspendApprover(ap) {
					sawOverride = true
				} else {
					sawDefault = true
				}
				return next(ctx, req)
			}
		}),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-approver-default",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatalf("default run: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-approver-override",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
		Approver:  override,
	}); err != nil {
		t.Fatalf("override run: %v", err)
	}
	if !sawDefault || !sawOverride {
		t.Fatalf("expected default and override Approver on context, default=%v override=%v", sawDefault, sawOverride)
	}
}

func TestToolOverrideDeduplicatesSpecs(t *testing.T) {
	first := testTool{
		spec: runtime.ToolSpec{Name: "ping", Description: "v1", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "v1"}, nil
		},
	}
	override := testTool{
		spec: runtime.ToolSpec{Name: "ping", Description: "v2", ReadOnly: true, InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "v2"}, nil
		},
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := runtime.New(
		runtime.WithSessionStore(runtime.NewEphemeralStore()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLLMProvider(prov),
		runtime.WithTools(first, override),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("call ping")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(prov.reqs[0].Tools) != 1 || prov.reqs[0].Tools[0].Description != "v2" {
		t.Fatalf("expected single overridden tool spec v2, got: %+v", prov.reqs[0].Tools)
	}
	var got string
	for _, msg := range prov.reqs[1].Messages {
		for _, b := range msg.Blocks {
			if b.ToolResult != nil {
				got = b.ToolResult.Content
			}
		}
	}
	if got != "v2" {
		t.Fatalf("expected overridden tool execution v2, got %q", got)
	}
}
