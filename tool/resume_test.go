package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

func TestResumeBatchRejectsNilCheckpointAndMissingApproval(t *testing.T) {
	r := tool.NewRunner(tool.RunnerConfig{})
	if _, err := r.ResumeBatch(context.Background(), 1, nil, runtime.ResumeDecision{}, nil); err == nil {
		t.Fatal("expected error for nil pending batch")
	}

	_, err := r.ResumeBatch(context.Background(), 1, &runtime.PendingBatch{
		Action: runtime.PendingAction{
			Kind:     runtime.SuspendKindApproval,
			ToolCall: runtime.ToolCall{ID: "c1", Name: "write"},
		},
	}, runtime.ResumeDecision{}, nil)
	if err == nil {
		t.Fatal("expected error when approval resume omits Approved")
	}
}

func TestResumeBatchTruncatesInjectedToolResult(t *testing.T) {
	r := tool.NewRunner(tool.RunnerConfig{})
	huge := strings.Repeat("x", 40*1024)
	outcome, err := r.ResumeBatch(context.Background(), 1, &runtime.PendingBatch{
		Action: runtime.PendingAction{
			Kind:     runtime.SuspendKindTool,
			ToolCall: runtime.ToolCall{ID: "c1", Name: "ask_user"},
		},
		OriginalOrder: []string{"c1"},
	}, runtime.ResumeDecision{
		ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "ask_user", Content: huge},
	}, []runtime.ToolCall{{ID: "c1", Name: "ask_user"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(outcome.Blocks) != 1 || outcome.Blocks[0].ToolResult == nil {
		t.Fatalf("expected one tool result, got %+v", outcome.Blocks)
	}
	got := outcome.Blocks[0].ToolResult.Content
	if len(got) >= len(huge) || !strings.Contains(got, "bytes truncated") {
		t.Fatalf("expected truncated injected result, got len=%d", len(got))
	}
}

func TestDisallowSuspendRejectsToolSuspension(t *testing.T) {
	suspTool := admissionTool{
		spec: runtime.ToolSpec{
			Name:        "async_op",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		fn: func(_ context.Context, _ runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{}, runtime.Suspend("waiting", nil)
		},
	}
	r := tool.NewRunner(tool.RunnerConfig{
		Resolve: func(context.Context, int) ([]runtime.ToolSpec, map[string]runtime.Tool, error) {
			return []runtime.ToolSpec{suspTool.Spec()}, map[string]runtime.Tool{"async_op": suspTool}, nil
		},
		Permission:      func() runtime.PermissionChecker { return allowAllChecker() },
		DisallowSuspend: true,
	})
	outcome, err := r.RunBatch(context.Background(), 1, "m1", []runtime.ToolCall{{ID: "c1", Name: "async_op", Input: json.RawMessage(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Pending != nil {
		t.Fatal("expected DisallowSuspend to block mid-batch suspension")
	}
	if len(outcome.Blocks) != 1 || outcome.Blocks[0].ToolResult == nil || !outcome.Blocks[0].ToolResult.IsError {
		t.Fatalf("expected tool error result, got %+v", outcome.Blocks)
	}
	if !strings.Contains(outcome.Blocks[0].ToolResult.Content, "cannot suspend") {
		t.Fatalf("unexpected rejection: %q", outcome.Blocks[0].ToolResult.Content)
	}
}

func TestResumeBatchDoesNotReApproveAdmittedCallsOrDuplicateToolStart(t *testing.T) {
	toolA := admissionTool{
		spec: runtime.ToolSpec{
			Name:        "op_a",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: runtime.ToolAnnotations{Concurrency: runtime.ToolConcurrencyParallel},
		},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "a-ok"}, nil
		},
	}
	toolB := admissionTool{
		spec: runtime.ToolSpec{
			Name:        "op_b",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: runtime.ToolAnnotations{Concurrency: runtime.ToolConcurrencyParallel},
		},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "b-ok"}, nil
		},
	}

	var approvalsA atomic.Int32
	approver := runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
		if call.ID == "c1" {
			approvalsA.Add(1)
			return true, nil
		}
		return false, runtime.Suspend("need approval for c2", nil)
	})
	askAll := runtime.PermissionCheckerFunc(func(_ context.Context, _ runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "confirm"}, nil
	})
	r := tool.NewRunner(tool.RunnerConfig{
		Resolve: func(context.Context, int) ([]runtime.ToolSpec, map[string]runtime.Tool, error) {
			return []runtime.ToolSpec{toolA.Spec(), toolB.Spec()}, map[string]runtime.Tool{
				"op_a": toolA,
				"op_b": toolB,
			}, nil
		},
		Permission:     func() runtime.PermissionChecker { return askAll },
		Approver:       approver,
		MaxConcurrency: 2,
	})

	startCounts := map[string]int{}
	sink := runtime.EventSinkFunc(func(ev runtime.Event) {
		if ev.Type == runtime.EventToolStart && ev.ToolCall != nil {
			startCounts[ev.ToolCall.ID]++
		}
	})
	ctx := runtime.WithRunContext(context.Background(), runtime.RunInfo{RunID: "r1", SessionID: "s1"}, sink)

	calls := []runtime.ToolCall{
		{ID: "c1", Name: "op_a", Input: json.RawMessage(`{}`)},
		{ID: "c2", Name: "op_b", Input: json.RawMessage(`{}`)},
	}
	res1, err := r.RunBatch(ctx, 1, "m1", calls)
	if err != nil {
		t.Fatal(err)
	}
	if res1.Pending == nil || res1.Pending.Action.ToolCall.ID != "c2" {
		t.Fatalf("expected suspension on c2, got %+v", res1.Pending)
	}
	if approvalsA.Load() != 1 {
		t.Fatalf("expected c1 approved once before suspend, got %d", approvalsA.Load())
	}

	approved := true
	res2, err := r.ResumeBatch(ctx, 1, res1.Pending, runtime.ResumeDecision{
		Token:    res1.Pending.Action.Token,
		Approved: &approved,
	}, calls)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Pending != nil || len(res2.Blocks) != 2 {
		t.Fatalf("expected 2 completed results after resume, got pending=%v blocks=%d", res2.Pending, len(res2.Blocks))
	}
	if approvalsA.Load() != 1 {
		t.Fatalf("c1 was re-approved on resume: count=%d", approvalsA.Load())
	}
	for _, id := range []string{"c1", "c2"} {
		if startCounts[id] != 1 {
			t.Fatalf("expected EventToolStart once for %s, got %d (all=%v)", id, startCounts[id], startCounts)
		}
	}
}

func TestRunBatchSteeringSkippedResultMarksIsError(t *testing.T) {
	t1 := admissionTool{
		spec: runtime.ToolSpec{Name: "step1", InputSchema: json.RawMessage(`{"type":"object"}`)},
		fn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "done"}, nil
		},
	}
	var interrupted atomic.Bool
	t1.fn = func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
		interrupted.Store(true)
		return runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "done"}, nil
	}
	r := tool.NewRunner(tool.RunnerConfig{
		Resolve: func(context.Context, int) ([]runtime.ToolSpec, map[string]runtime.Tool, error) {
			return []runtime.ToolSpec{t1.Spec()}, map[string]runtime.Tool{"step1": t1}, nil
		},
		Permission:   func() runtime.PermissionChecker { return allowAllChecker() },
		HasInterrupt: func() bool { return interrupted.Load() },
	})
	res, err := r.RunBatch(context.Background(), 1, "m1", []runtime.ToolCall{
		{ID: "c1", Name: "step1", Input: json.RawMessage(`{}`)},
		{ID: "c2", Name: "step1", Input: json.RawMessage(`{}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Blocks) != 2 || res.Blocks[1].ToolResult == nil {
		t.Fatalf("expected 2 blocks, got %+v", res.Blocks)
	}
	if !res.Blocks[1].ToolResult.IsError {
		t.Fatalf("steering-skipped tool result must set IsError=true: %+v", res.Blocks[1].ToolResult)
	}
}
