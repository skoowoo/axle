package axle_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool"
)

type scriptModelProvider struct {
	mu    sync.Mutex
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	onReq func(idx int, req runtime.ModelRequest)
}

func (p *scriptModelProvider) ID() string { return "script" }

func (p *scriptModelProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.mu.Lock()
	idx := len(p.reqs)
	p.reqs = append(p.reqs, req)
	var evs []runtime.ModelEvent
	if idx < len(p.turns) {
		evs = p.turns[idx]
	}
	cb := p.onReq
	p.mu.Unlock()
	if cb != nil {
		cb(idx, req)
	}
	return &scriptModelStream{evs: evs}, nil
}

type scriptModelStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *scriptModelStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *scriptModelStream) Close() error { return nil }

func TestSteerInterruptSkipsRemainingSequentialTools(t *testing.T) {
	ctx := context.Background()
	tool1Started := make(chan struct{})
	tool1Continue := make(chan struct{})
	var tool2Ran atomic.Bool

	t1 := tool.NewFunc("step1", "first mutating tool", func(context.Context, struct{}) (string, error) {
		close(tool1Started)
		<-tool1Continue
		return "step1-done", nil
	})
	t2 := tool.NewFunc("step2", "second mutating tool", func(context.Context, struct{}) (string, error) {
		tool2Ran.Store(true)
		return "step2-done", nil
	})

	prov := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "step1", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "step2", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "redirected"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	h, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: prov, Model: "script/m"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{t1, t2}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	done := make(chan *runtime.RunResult, 1)
	go func() {
		res, rerr := h.RunText(ctx, "steer-s1", "do both steps")
		if rerr != nil {
			t.Errorf("RunText: %v", rerr)
		}
		done <- res
	}()

	<-tool1Started
	if !h.IsRunning("steer-s1") {
		t.Fatal("expected session to report IsRunning=true")
	}
	if !h.Steer("steer-s1", runtime.TextBlock("stop step2 and redirect")) {
		t.Fatal("expected Steer to be accepted")
	}
	close(tool1Continue)

	res := <-done
	if res == nil || res.Message.Text() != "redirected" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if tool2Ran.Load() {
		t.Fatal("expected step2 to be skipped after SteerInterrupt")
	}
}

func TestFollowUpRunsAfterTurnCompletion(t *testing.T) {
	ctx := context.Background()
	var h *axle.Harness
	prov := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "first"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "second"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
		onReq: func(idx int, _ runtime.ModelRequest) {
			if idx == 0 {
				if !h.FollowUp("fu-s1", runtime.TextBlock("and one more thing")) {
					t.Errorf("expected FollowUp accepted while running")
				}
			}
		},
	}
	var err error
	h, err = axle.Open(ctx, axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "script/m"},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := h.RunText(ctx, "fu-s1", "start")
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 2 || res.Message.Text() != "second" {
		t.Fatalf("expected 2 steps ending with 'second', got steps=%d text=%q", res.Steps, res.Message.Text())
	}
}

func TestTwoStageSuspendApprovalThenAsyncToolAndCancel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	asyncTool := tool.NewFunc("deploy", "async deploy", func(context.Context, struct{}) (string, error) {
		return "", runtime.Suspend("waiting for webhook", map[string]any{"job": "j-42"})
	})

	// Process 1: approval suspend.
	prov1 := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "deploy", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}},
	}
	h1, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: prov1, Model: "script/m"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{asyncTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}, Approver: runtime.SuspendApprover()},
		Session:    axle.SessionConfig{Dir: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := h1.RunText(ctx, "two-stage", "deploy now")
	_ = h1.Close()
	if err != nil || res1.StopReason != runtime.StopSuspended || res1.PendingAction == nil || res1.PendingAction.Kind != runtime.SuspendKindApproval {
		t.Fatalf("expected stage 1 approval suspend, got res=%+v err=%v", res1, err)
	}

	// Process 2: approve -> tool executes and suspends as SuspendKindTool.
	h2, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: &scriptModelProvider{}, Model: "script/m"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{asyncTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModeSupervised}, Approver: runtime.SuspendApprover()},
		Session:    axle.SessionConfig{Dir: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	approved := true
	res2, err := h2.ResumeSuspended(ctx, axle.ResumeInput{
		SessionID: "two-stage",
		Token:     res1.PendingAction.Token,
		Approved:  &approved,
	})
	if err != nil || res2.StopReason != runtime.StopSuspended || res2.PendingAction == nil || res2.PendingAction.Kind != runtime.SuspendKindTool {
		t.Fatalf("expected stage 2 tool suspend, got res=%+v err=%v", res2, err)
	}
	// New Run must be blocked while suspended.
	if _, err := h2.RunText(ctx, "two-stage", "new msg"); !errors.Is(err, runtime.ErrSessionSuspended) {
		t.Fatalf("expected ErrSessionSuspended, got %v", err)
	}
	// Invalid token must fail.
	if _, err := h2.ResumeSuspended(ctx, axle.ResumeInput{SessionID: "two-stage", Token: "wrong"}); !errors.Is(err, runtime.ErrInvalidResumeToken) {
		t.Fatalf("expected ErrInvalidResumeToken, got %v", err)
	}
	// CancelPending unblocks the session.
	if err := h2.CancelPending(ctx, "two-stage", "timed out"); err != nil {
		t.Fatalf("CancelPending: %v", err)
	}
	if pend, err := h2.Pending(ctx, "two-stage"); err != nil || pend != nil {
		t.Fatalf("expected nil Pending after cancel, got %+v err=%v", pend, err)
	}
	_ = h2.Close()

	// Process 3: fresh Run succeeds after cancel.
	prov3 := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventTextDelta, Delta: "recovered"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		}},
	}
	h3, err := axle.Open(ctx, axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov3, Model: "script/m"},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Dir: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	res3, err := h3.RunText(ctx, "two-stage", "continue")
	if err != nil || !strings.Contains(res3.Message.Text(), "recovered") {
		t.Fatalf("expected recovered run after CancelPending, got res=%+v err=%v", res3, err)
	}
}

func TestSameSessionSerializesAndDistinctSessionsDoNotBlock(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()

	var inFlight atomic.Int32
	var overlap atomic.Bool
	prov := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "r1"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "r2"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
		onReq: func(_ int, _ runtime.ModelRequest) {
			if inFlight.Add(1) > 1 {
				overlap.Store(true)
			}
			time.Sleep(40 * time.Millisecond)
			inFlight.Add(-1)
		},
	}

	h, err := axle.Open(ctx, axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "script/m"},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: st},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.RunText(ctx, "same-sess", "hi"); err != nil {
				t.Errorf("RunText: %v", err)
			}
		}()
	}
	wg.Wait()
	if overlap.Load() {
		t.Fatal("concurrent runs on the same session must serialize")
	}
}

func TestNoPersistIsolatesRecallToolAndCueFromPersistentStore(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	if _, err := st.OpenOrCreate(ctx, "compacted-s1", runtime.SessionMeta{}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, "compacted-s1", runtime.Record{
		ID:      "m1",
		Seq:     1,
		Kind:    runtime.RecordMessage,
		Message: &runtime.Message{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("secret prior history")}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, "compacted-s1", runtime.Record{
		ID:      "c1",
		Seq:     2,
		Kind:    runtime.RecordCompact,
		Summary: "prior summary",
	}); err != nil {
		t.Fatal(err)
	}

	prov := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ephemeral ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "persisted ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	h, err := axle.Open(ctx, axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "script/m"},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: st},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Run 1: NoPersist=true on the same session ID must NOT expose recall_history or recall cues.
	if _, err := h.Run(ctx, axle.RunInput{
		SessionID: "compacted-s1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("isolated turn")},
		NoPersist: true,
	}); err != nil {
		t.Fatalf("ephemeral Run: %v", err)
	}

	// Run 2: Persisted run on the same session ID MUST expose recall_history.
	if _, err := h.Run(ctx, axle.RunInput{
		SessionID: "compacted-s1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("persisted turn")},
	}); err != nil {
		t.Fatalf("persisted Run: %v", err)
	}

	hasRecallTool := func(req runtime.ModelRequest) bool {
		for _, spec := range req.Tools {
			if spec.Name == "recall_history" {
				return true
			}
		}
		return false
	}
	hasRecallCue := func(req runtime.ModelRequest) bool {
		for _, msg := range req.Messages {
			if strings.Contains(msg.Text(), "recall_history") {
				return true
			}
		}
		return false
	}

	if len(prov.reqs) != 2 {
		t.Fatalf("expected 2 model requests, got %d", len(prov.reqs))
	}
	if hasRecallTool(prov.reqs[0]) || hasRecallCue(prov.reqs[0]) {
		t.Fatalf("NoPersist run leaked persistent store recall tool or cue: tools=%v", prov.reqs[0].Tools)
	}
	if !hasRecallTool(prov.reqs[1]) {
		t.Fatalf("persisted compacted run missing recall_history tool: tools=%v", prov.reqs[1].Tools)
	}
}

func TestSubagentUsageRollsUpIntoEventRunEndAndRunResult(t *testing.T) {
	ctx := context.Background()

	subProv := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventTextDelta, Delta: "sub done"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 100, OutputTokens: 40}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subTool, err := axle.NewSubAgentTool(axle.SubAgentConfig{
		Name:             "helper",
		LLMProvider:      subProv,
		Model:            "script/sub",
		DisableWorkspace: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	parentProv := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-sub",
					Name:  "helper",
					Input: json.RawMessage(`{"task":"compute"}`),
				}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 10, OutputTokens: 5}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "parent done"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 20, OutputTokens: 10}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var runEndUsage runtime.Usage
	var sawRunEnd bool
	sink := runtime.EventSinkFunc(func(ev runtime.Event) {
		if ev.Type == runtime.EventRunEnd && ev.Usage != nil {
			runEndUsage = *ev.Usage
			sawRunEnd = true
		}
	})

	h, err := axle.Open(ctx, axle.Config{
		Model:      axle.ModelConfig{LLMProvider: parentProv, Model: "script/parent"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{subTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
		Sinks:      []runtime.EventSink{sink},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := h.RunText(ctx, "sub-usage-s1", "delegate")
	if err != nil {
		t.Fatalf("RunText: %v", err)
	}
	if !sawRunEnd {
		t.Fatal("expected EventRunEnd with Usage")
	}
	wantIn, wantOut := 130, 55
	if res.TotalUsage.InputTokens != wantIn || res.TotalUsage.OutputTokens != wantOut {
		t.Fatalf("RunResult.TotalUsage = %+v, want in=%d out=%d", res.TotalUsage, wantIn, wantOut)
	}
	if runEndUsage.InputTokens != wantIn || runEndUsage.OutputTokens != wantOut {
		t.Fatalf("EventRunEnd.Usage = %+v, want in=%d out=%d", runEndUsage, wantIn, wantOut)
	}
}

func TestSubagentClearsInheritedApprovedCallContext(t *testing.T) {
	ctx := context.Background()
	var childSawApproved atomic.Bool
	probeTool := tool.NewFunc("probe", "inspect ctx", func(ctx context.Context, _ struct{}) (string, error) {
		childSawApproved.Store(runtime.IsApprovedCall(ctx))
		return "ok", nil
	}, tool.WithReadOnly())

	subProv := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "probe", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subTool, err := axle.NewSubAgentTool(axle.SubAgentConfig{
		Name:             "isolated",
		LLMProvider:      subProv,
		Model:            "script/sub",
		DisableWorkspace: true,
		Tools:            []runtime.Tool{probeTool},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an approved parent call context (as produced by ResumeSuspended).
	parentCtx := runtime.WithApprovedCall(ctx)
	res, err := subTool.Execute(parentCtx, runtime.ToolCall{
		ID:    "parent-call-1",
		Name:  "isolated",
		Input: json.RawMessage(`{"task":"run probe"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("subTool.Execute failed: res=%+v err=%v", res, err)
	}
	if childSawApproved.Load() {
		t.Fatal("sub-agent inherited parent ApprovedCall marker; child shell approvals could be bypassed")
	}
}

func TestRuntimeRunNilToolsHandlesModelToolCallWithoutPanic(t *testing.T) {
	prov := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "ghost", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}},
	}
	_, err := runtime.Run(context.Background(), runtime.Deps{
		Model: llmprovider.NewModel(prov, nil),
	}, runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	})
	if err == nil || !strings.Contains(err.Error(), "no ToolRunner") {
		t.Fatalf("expected explicit error for tool calls with nil ToolRunner, got %v", err)
	}
}

func TestWrapUpDoesNotBypassMaxDuration(t *testing.T) {
	ch := policy.NewRunPolicy(policy.Chain(
		policy.MaxSteps(2),
		policy.MaxDuration(1*time.Second),
		policy.WrapUp(),
	), 4)
	dec := ch.BeforeModel(context.Background(), runtime.StepState{
		Step:       2,
		Elapsed:    2 * time.Second,
		HasHistory: true,
	})
	if dec.Action != runtime.DecisionStop || dec.StopReason != runtime.StopMaxDuration {
		t.Fatalf("expected hard StopMaxDuration to override WrapUp, got %+v", dec)
	}
}

func TestSteerUndeliveredReturnedOnSuspend(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	suspTool := tool.NewFunc("hold", "suspends after steer", func(_ context.Context, _ struct{}) (string, error) {
		close(started)
		<-release
		return "", runtime.Suspend("need input", nil)
	})

	prov := &scriptModelProvider{
		turns: [][]runtime.ModelEvent{{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "t1", Name: "hold", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}},
	}
	h, err := axle.Open(context.Background(), axle.Config{
		Model:      axle.ModelConfig{LLMProvider: prov, Model: "script/test"},
		Tools:      axle.ToolsConfig{Static: []runtime.Tool{suspTool}},
		Workspace:  axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Rules: &permission.Rules{Mode: permission.ModePermissive}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	done := make(chan *runtime.RunResult, 1)
	go func() {
		res, rerr := h.RunText(context.Background(), "undelivered-susp", "go")
		if rerr != nil {
			t.Errorf("RunText: %v", rerr)
		}
		done <- res
	}()

	<-started
	if ok := h.Steer("undelivered-susp", runtime.TextBlock("queued steer")); !ok {
		t.Fatal("expected Steer to be accepted while run is active")
	}
	close(release)

	res := <-done
	if res == nil || res.StopReason != runtime.StopSuspended {
		t.Fatalf("expected StopSuspended, got %+v", res)
	}
	if len(res.Undelivered) != 1 || res.Undelivered[0].Message.Text() != "queued steer" {
		t.Fatalf("expected undelivered steer message in RunResult.Undelivered, got %+v", res.Undelivered)
	}
}
