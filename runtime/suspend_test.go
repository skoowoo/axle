package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/dispatch"
)

func newTestAgent(opts ...runtime.Option) (*runtime.Agent, error) {
	return runtime.New(append([]runtime.Option{
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLoopPolicies(policy.DefaultPolicies()...),
	}, opts...)...)
}

type funcTool struct {
	name     string
	readOnly bool
	fn       func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error)
}

func (f *funcTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        f.name,
		ReadOnly:    f.readOnly,
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
}

func (f *funcTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	return f.fn(ctx, call)
}

func TestSuspendAndResumeApprovalAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()

	var readCalls, deployCalls, notifyCalls atomic.Int32
	makeTools := func() []runtime.Tool {
		return []runtime.Tool{
			&funcTool{
				name:     "read_info",
				readOnly: true,
				fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
					readCalls.Add(1)
					return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "status=ok"}, nil
				},
			},
			&funcTool{
				name: "deploy",
				fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
					deployCalls.Add(1)
					return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "deployed v2"}, nil
				},
			},
			&funcTool{
				name: "notify",
				fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
					notifyCalls.Add(1)
					return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "notified team"}, nil
				},
			},
		}
	}

	pol := runtime.PermissionCheckerFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		switch call.Name {
		case "read_info", "notify":
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		case "deploy":
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "deploy requires human signoff"}, nil
		default:
			return permission.NewModeChecker(permission.ModeSupervised).Evaluate(ctx, call, spec)
		}
	})

	// Process 1: runs read_info, then suspends on deploy approval before notify runs.
	prov1 := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "read_info", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "deploy", Input: json.RawMessage(`{"version":"v2"}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c3", Name: "notify", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
		},
	}

	store1, err := store.NewJSONLStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	ag1, err := newTestAgent(
		runtime.WithLLMProvider(prov1),
		runtime.WithSessionStore(store1),
		runtime.WithTools(makeTools()...),
		runtime.WithPermissionChecker(pol),
		runtime.WithApprover(runtime.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "cross-proc-suspend"
	res1, err := ag1.Run(ctx, runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("deploy v2 and notify")},
	})
	if err != nil {
		t.Fatalf("Run returned unexpected error on suspend: %v", err)
	}
	if res1.StopReason != "suspended" || res1.PendingAction == nil {
		t.Fatalf("expected suspended result, got %+v", res1)
	}
	if res1.PendingAction.Kind != runtime.SuspendKindApproval || res1.PendingAction.ToolCall.Name != "deploy" {
		t.Fatalf("unexpected PendingAction: %+v", res1.PendingAction)
	}
	if readCalls.Load() != 1 || deployCalls.Load() != 0 || notifyCalls.Load() != 0 {
		t.Fatalf("unexpected call counts before resume: read=%d deploy=%d notify=%d", readCalls.Load(), deployCalls.Load(), notifyCalls.Load())
	}

	// Calling Run while suspended must be rejected cleanly.
	if _, err := ag1.Run(ctx, runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("another prompt")},
	}); !errors.Is(err, runtime.ErrSessionSuspended) {
		t.Fatalf("expected ErrSessionSuspended, got %v", err)
	}

	// Process 2: brand new Agent instance reading the exact same JSONL store on disk!
	prov2 := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Release v2 deployed and team notified."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	store2, err := store.NewJSONLStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	ag2, err := newTestAgent(
		runtime.WithLLMProvider(prov2),
		runtime.WithSessionStore(store2),
		runtime.WithTools(makeTools()...),
		runtime.WithPermissionChecker(pol),
		runtime.WithApprover(runtime.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	pending, err := ag2.Pending(ctx, sid)
	if err != nil || pending == nil || pending.Token != res1.PendingAction.Token {
		t.Fatalf("Process 2 PendingAction mismatch: pending=%+v err=%v", pending, err)
	}

	// Wrong token must fail.
	approved := true
	if _, err := ag2.ResumeSuspended(ctx, runtime.ResumeInput{
		SessionID: sid,
		Token:     "wrong-token",
		Approved:  &approved,
	}); !errors.Is(err, runtime.ErrInvalidResumeToken) {
		t.Fatalf("expected ErrInvalidResumeToken, got %v", err)
	}

	// Valid resume completes deploy + remaining notify without re-running read_info.
	res2, err := ag2.ResumeSuspended(ctx, runtime.ResumeInput{
		SessionID: sid,
		Token:     pending.Token,
		Approved:  &approved,
	})
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if res2.StopReason != "end_turn" || res2.Message.Text() != "Release v2 deployed and team notified." {
		t.Fatalf("unexpected resume result: %+v", res2)
	}
	if readCalls.Load() != 1 || deployCalls.Load() != 1 || notifyCalls.Load() != 1 {
		t.Fatalf("unexpected call counts after resume: read=%d deploy=%d notify=%d", readCalls.Load(), deployCalls.Load(), notifyCalls.Load())
	}

	// Verify tool results sent to model preserved original call order [c1, c2, c3].
	var order []string
	for _, m := range prov2.reqs[0].Messages {
		if m.Role == runtime.RoleTool {
			for _, b := range m.Blocks {
				if b.ToolResult != nil {
					order = append(order, b.ToolResult.ToolCallID+":"+b.ToolResult.Content)
				}
			}
		}
	}
	wantOrder := "c1:status=ok,c2:deployed v2,c3:notified team"
	if got := strings.Join(order, ","); got != wantOrder {
		t.Fatalf("RoleTool order = %q, want %q", got, wantOrder)
	}

	// Replay with the same token must fail idempotently.
	if _, err := ag2.ResumeSuspended(ctx, runtime.ResumeInput{
		SessionID: sid,
		Token:     pending.Token,
		Approved:  &approved,
	}); !errors.Is(err, runtime.ErrNoPendingAction) {
		t.Fatalf("expected ErrNoPendingAction on replay, got %v", err)
	}
}

func TestSuspendApprovalRejectedContinuesConversation(t *testing.T) {
	ctx := context.Background()
	var ran atomic.Int32
	delTool := &funcTool{
		name: "delete_db",
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			ran.Add(1)
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "deleted"}, nil
		},
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "d1", Name: "delete_db", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Understood, skipping deletion."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := newTestAgent(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(delTool),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
		runtime.WithApprover(runtime.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	res1, err := ag.Run(ctx, runtime.RunInput{
		SessionID: "reject-sess",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("delete the staging db")},
	})
	if err != nil || res1.PendingAction == nil {
		t.Fatalf("expected suspension, res=%+v err=%v", res1, err)
	}

	denied := false
	res2, err := ag.ResumeSuspended(ctx, runtime.ResumeInput{
		SessionID:    "reject-sess",
		Token:        res1.PendingAction.Token,
		Approved:     &denied,
		RejectReason: "wait until Monday",
	})
	if err != nil {
		t.Fatalf("Resume reject failed: %v", err)
	}
	if ran.Load() != 0 {
		t.Fatalf("rejected tool should not have executed")
	}
	if res2.Message.Text() != "Understood, skipping deletion." {
		t.Fatalf("unexpected response: %q", res2.Message.Text())
	}
}

func TestTwoStageApprovalThenAsyncToolSuspend(t *testing.T) {
	ctx := context.Background()
	ciTool := &funcTool{
		name: "trigger_ci",
		fn: func(_ context.Context, _ runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{}, runtime.Suspend("waiting for CI webhook", map[string]any{"jobId": "job-42"})
		},
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "ci-1", Name: "trigger_ci", Input: json.RawMessage(`{"branch":"main"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "CI build passed!"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := newTestAgent(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(ciTool),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
		runtime.WithApprover(runtime.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Stage 1: suspends for human approval.
	res1, err := ag.Run(ctx, runtime.RunInput{
		SessionID: "two-stage",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("run CI on main")},
	})
	if err != nil || res1.PendingAction == nil || res1.PendingAction.Kind != runtime.SuspendKindApproval {
		t.Fatalf("stage 1 expected approval suspend, got res=%+v err=%v", res1, err)
	}

	// Stage 2: human approves -> tool runs and suspends awaiting async webhook!
	approved := true
	res2, err := ag.ResumeSuspended(ctx, runtime.ResumeInput{
		SessionID: "two-stage",
		Token:     res1.PendingAction.Token,
		Approved:  &approved,
	})
	if err != nil || res2.PendingAction == nil || res2.PendingAction.Kind != runtime.SuspendKindTool {
		t.Fatalf("stage 2 expected tool suspend, got res=%+v err=%v", res2, err)
	}
	if res2.PendingAction.Token == res1.PendingAction.Token {
		t.Fatalf("expected fresh token for stage 2 suspension")
	}
	if res2.PendingAction.Payload["jobId"] != "job-42" {
		t.Fatalf("missing payload jobId: %+v", res2.PendingAction.Payload)
	}

	// Stage 3: webhook supplies tool output (omitting ToolCallID/Name to test auto-fill).
	res3, err := ag.ResumeSuspended(ctx, runtime.ResumeInput{
		SessionID:  "two-stage",
		Token:      res2.PendingAction.Token,
		ToolResult: &runtime.ToolResult{Content: "CI green (38/38 tests passed)"},
	})
	if err != nil {
		t.Fatalf("stage 3 resume failed: %v", err)
	}
	if res3.StopReason != "end_turn" || res3.Message.Text() != "CI build passed!" {
		t.Fatalf("unexpected stage 3 result: %+v", res3)
	}
}

func TestCancelPendingUnblocksSessionForNewRuns(t *testing.T) {
	ctx := context.Background()
	asyncTool := &funcTool{
		name:     "slow_job",
		readOnly: true,
		fn: func(_ context.Context, _ runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{}, runtime.Suspend("waiting external", nil)
		},
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "j1", Name: "slow_job", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Fresh start ok."},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := newTestAgent(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(asyncTool),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "cancel-sess"
	res1, err := ag.Run(ctx, runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("start job")},
	})
	if err != nil || res1.PendingAction == nil {
		t.Fatalf("expected suspend, res=%+v err=%v", res1, err)
	}

	if err := ag.CancelPending(ctx, sid, "user closed ticket"); err != nil {
		t.Fatalf("CancelPending failed: %v", err)
	}
	if p, err := ag.Pending(ctx, sid); err != nil || p != nil {
		t.Fatalf("expected nil PendingAction after cancel, got p=%+v err=%v", p, err)
	}

	res2, err := ag.Run(ctx, runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("new question")},
	})
	if err != nil || res2.Message.Text() != "Fresh start ok." {
		t.Fatalf("expected fresh Run to succeed after cancel, res=%+v err=%v", res2, err)
	}
}

func TestResumeRestoresRepeatFailProgress(t *testing.T) {
	broken := &funcTool{
		name:     "broken",
		readOnly: true,
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			if call.ID == "c3" {
				return runtime.ToolResult{}, runtime.Suspend("hold broken", nil)
			}
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "boom", IsError: true}, nil
		},
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c3", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "should not continue"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := newTestAgent(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(broken),
		runtime.WithLoopPolicies(policy.WithGuards(policy.MaxSteps(64), policy.RepeatFail(3))...),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "resume-repeat-fail"
	res1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("retry broken")},
	})
	if err != nil || res1.StopReason != runtime.StopSuspended || res1.PendingAction == nil {
		t.Fatalf("expected suspend after two failures, res=%+v err=%v", res1, err)
	}

	recs, err := ag.SessionStore().Load(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	var cp *runtime.SuspendCheckpoint
	for i := range recs {
		if recs[i].Suspend != nil {
			cp = recs[i].Suspend
		}
	}
	if cp == nil || cp.RepeatFailCount != 2 || cp.ConsecutiveToolErrors != 2 || cp.LastFailSig == "" {
		t.Fatalf("checkpoint missing fail progress: %+v", cp)
	}

	res2, err := ag.ResumeSuspended(context.Background(), runtime.ResumeInput{
		SessionID: sid,
		Token:     res1.PendingAction.Token,
		ToolResult: &runtime.ToolResult{
			ToolCallID: "c3",
			Name:       "broken",
			Content:    "boom",
			IsError:    true,
		},
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res2.StopReason != runtime.StopRepeatFail {
		t.Fatalf("expected StopRepeatFail after restored streak, got %q", res2.StopReason)
	}
	if len(prov.reqs) != 3 {
		t.Fatalf("resume must stop on restored repeat-fail without another model call, got %d requests", len(prov.reqs))
	}
}

func TestResumeRecordsLastStepReminder(t *testing.T) {
	peek := &funcTool{
		name:     "peek",
		readOnly: true,
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "ok"}, nil
		},
	}
	hold := &funcTool{
		name:     "hold",
		readOnly: true,
		fn: func(_ context.Context, _ runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{}, runtime.Suspend("hold", nil)
		},
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "h1", Name: "hold", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := newTestAgent(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(peek, hold),
		runtime.WithLoopPolicies(policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))...),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "resume-last-step"
	res1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("peek then hold")},
	})
	if err != nil || res1.PendingAction == nil {
		t.Fatalf("expected suspend, res=%+v err=%v", res1, err)
	}
	if _, err := ag.ResumeSuspended(context.Background(), runtime.ResumeInput{
		SessionID:  sid,
		Token:      res1.PendingAction.Token,
		ToolResult: &runtime.ToolResult{ToolCallID: "h1", Name: "hold", Content: "released"},
	}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if len(prov.reqs) != 3 {
		t.Fatalf("expected 3 model requests, got %d", len(prov.reqs))
	}
	got := prov.reqs[2].Messages[len(prov.reqs[2].Messages)-1].Text()
	if !strings.Contains(got, "Last step: 1 tool call, 0 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("resume missing last-step reminder, got %q", got)
	}
}

func TestResumeReportsFactualParallelismAcrossSuspend(t *testing.T) {
	peek := &funcTool{
		name:     "peek",
		readOnly: true,
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "ok"}, nil
		},
	}
	// Require approval on the first call so the 2-call parallel wave suspends
	// in Phase 1 admission before either call runs concurrently.
	askFirst := runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if call.ID == "p1" {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "confirm"}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	})
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p2", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := newTestAgent(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(peek),
		runtime.WithPermissionChecker(askFirst),
		runtime.WithApprover(runtime.SuspendApprover()),
		runtime.WithLoopPolicies(policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))...),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "resume-factual-parallel"
	res1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("peek twice")},
	})
	if err != nil || res1.PendingAction == nil {
		t.Fatalf("expected suspend, res=%+v err=%v", res1, err)
	}
	approved := true
	if _, err := ag.ResumeSuspended(context.Background(), runtime.ResumeInput{
		SessionID: sid,
		Token:     res1.PendingAction.Token,
		Approved:  &approved,
	}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
	if !strings.Contains(got, "Last step: 2 tool calls, 0 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("expected factual sequential parallelism 1 of 8 across suspend, got %q", got)
	}
}

func TestResumeRestoresStepStateInput(t *testing.T) {
	writeTool := &funcTool{
		name: "deploy",
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "deploy", Content: "deployed"}, nil
		},
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "d1", Name: "deploy", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "all set"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var resumedInput string
	ag, err := newTestAgent(
		runtime.WithLLMProvider(prov),
		runtime.WithModel("mock/test"),
		runtime.WithTools(writeTool),
		runtime.WithApprover(runtime.SuspendApprover()),
		runtime.WithStepReminders(runtime.ReminderFunc(func(_ context.Context, st runtime.ReminderState) (string, error) {
			if len(st.Input) > 0 {
				resumedInput = st.Input[0].Text
			}
			return "", nil
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	res1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "resume-input-sess",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("deploy v2")},
	})
	if err != nil || res1.StopReason != runtime.StopSuspended || res1.PendingAction == nil {
		t.Fatalf("expected suspend, got res=%+v err=%v", res1, err)
	}

	resumedInput = ""
	approved := true
	res2, err := ag.ResumeSuspended(context.Background(), runtime.ResumeInput{
		SessionID: "resume-input-sess",
		Token:     res1.PendingAction.Token,
		Approved:  &approved,
	})
	if err != nil || res2.StopReason != runtime.StopEndTurn {
		t.Fatalf("expected clean resume, got res=%+v err=%v", res2, err)
	}
	if resumedInput != "deploy v2" {
		t.Fatalf("expected ResumeSuspended StepReminder to receive original user input %q, got %q", "deploy v2", resumedInput)
	}
}
