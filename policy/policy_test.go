package policy_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/runtime"
)

func TestBuiltinLoopNoticesByMode(t *testing.T) {
	t.Run("normal mode combines state, budget, and failure notice", func(t *testing.T) {
		snap := policy.NoticeSnapshot{
			Step:                  4,
			MaxSteps:              4,
			RepeatFailLimit:       3,
			MaxToolConcurrency:    8,
			Elapsed:               12 * time.Second,
			RepeatFailCount:       2,
			ConsecutiveToolErrors: 3,
			LastBatch: runtime.BatchStats{
				Calls:        3,
				Errors:       1,
				ParallelUsed: 2,
			},
		}
		var parts []string
		for _, fn := range policy.DefaultNotices() {
			if s := strings.TrimSpace(fn(snap)); s != "" {
				parts = append(parts, s)
			}
		}
		got := strings.Join(parts, "\n\n")
		for _, want := range []string{
			"Run state: step 4 of 4 (0 remaining). Elapsed 12s.",
			"Last step: 3 tool calls, 1 error, parallel used 2 of 8 budget.",
			"Step budget notice: this is the final step (4 of 4).",
			"Failure repetition notice:",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in:\n%s", want, got)
			}
		}
		for _, unwanted := range []string{"Consecutive failure notice:", "Tools are now disabled"} {
			if strings.Contains(got, unwanted) {
				t.Fatalf("unexpected %q in:\n%s", unwanted, got)
			}
		}
	})

	t.Run("wrap-up mode suppresses step-budget and retry failure notices", func(t *testing.T) {
		snap := policy.NoticeSnapshot{
			WrapUp:                true,
			Step:                  3,
			MaxSteps:              2,
			RepeatFailLimit:       3,
			MaxToolConcurrency:    8,
			Elapsed:               5 * time.Second,
			RepeatFailCount:       2,
			ConsecutiveToolErrors: 3,
			LastBatch: runtime.BatchStats{
				Calls:        1,
				Errors:       1,
				ParallelUsed: 1,
			},
		}
		var parts []string
		for _, fn := range policy.DefaultNotices() {
			if s := strings.TrimSpace(fn(snap)); s != "" {
				parts = append(parts, s)
			}
		}
		got := strings.Join(parts, "\n\n")
		for _, want := range []string{
			"Run state: final wrap-up (step limit 2 reached). Elapsed 5s.",
			"Last step: 1 tool call, 1 error, parallel used 1 of 8 budget.",
			"Step limit reached. Tools are now disabled.",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in:\n%s", want, got)
			}
		}
		for _, unwanted := range []string{
			"step 3 of 2",
			"Step budget notice:",
			"Failure repetition notice:",
			"Consecutive failure notice:",
		} {
			if strings.Contains(got, unwanted) {
				t.Fatalf("unexpected %q in wrap-up reminder:\n%s", unwanted, got)
			}
		}
	})
}

func TestToolBatchStatsNoticeAndFailureThreshold(t *testing.T) {
	got := policy.FormatToolBatchNotice(runtime.BatchStats{Calls: 2, Errors: 2, ParallelUsed: 0}, 8)
	want := "Last step: 2 tool calls, 2 errors, parallel used 0 of 8 budget."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := policy.FailureNotice(policy.NoticeSnapshot{
		RepeatFailCount: 1,
		RepeatFailLimit: 3,
	}); got != "" {
		t.Fatalf("expected no repeat-fail warning at 1/3, got %q", got)
	}
}

func TestGuardsAndSharedBudgetEnforceLimits(t *testing.T) {
	ctx := t.Context()

	if got := policy.MaxTokenLimit(policy.MaxTotalTokens(1000), policy.MaxTotalTokens(500)); got != 500 {
		t.Fatalf("MaxTokenLimit = %d, want 500", got)
	}

	if dec := policy.MaxSteps(2).BeforeModel(ctx, runtime.StepState{Step: 3}); dec.Action != runtime.DecisionStop || dec.StopReason != runtime.StopMaxSteps {
		t.Fatalf("expected MaxSteps stop, got %+v", dec)
	}
	if dec := policy.MaxTotalTokens(100).BeforeModel(ctx, runtime.StepState{TotalUsage: runtime.Usage{InputTokens: 60, OutputTokens: 50}}); dec.Action != runtime.DecisionStop || dec.StopReason != runtime.StopTokenBudget {
		t.Fatalf("expected MaxTotalTokens stop, got %+v", dec)
	}
	if dec := policy.MaxDuration(time.Second).BeforeModel(ctx, runtime.StepState{Elapsed: 2 * time.Second}); dec.Action != runtime.DecisionStop || dec.StopReason != runtime.StopMaxDuration {
		t.Fatalf("expected MaxDuration stop, got %+v", dec)
	}
	custom := policy.StopFunc(func(_ context.Context, st runtime.StepState) (bool, runtime.StopReason) {
		return st.Step >= 5, runtime.StopReason("custom_halt")
	})
	if dec := custom.BeforeModel(ctx, runtime.StepState{Step: 5}); dec.Action != runtime.DecisionStop || dec.StopReason != "custom_halt" {
		t.Fatalf("expected StopFunc custom_halt, got %+v", dec)
	}

	// WrapUp converts StopMaxSteps into DecisionFinalTurn inside a policy chain.
	ch := policy.NewRunPolicy(policy.Chain(policy.MaxSteps(2), policy.WrapUp(), policy.Notices()), 8)
	dec := ch.BeforeModel(ctx, runtime.StepState{Step: 3, HasHistory: true})
	if dec.Action != runtime.DecisionFinalTurn || dec.StopReason != runtime.StopMaxSteps || !strings.Contains(dec.Reminder, "Tools are now disabled") {
		t.Fatalf("expected WrapUp FinalTurn decision, got %+v", dec)
	}

	// SharedBudget propagates usage and ceiling across contexts.
	sb := policy.NewSharedBudget(100)
	sb.Add(runtime.Usage{InputTokens: 60, OutputTokens: 50})
	if !sb.Exceeded() {
		t.Fatal("expected SharedBudget exceeded")
	}
	subCtx := policy.WithSharedBudget(ctx, sb)
	if dec := policy.BudgetGuard(nil).BeforeModel(subCtx, runtime.StepState{}); dec.Action != runtime.DecisionStop || dec.StopReason != runtime.StopTokenBudget {
		t.Fatalf("expected BudgetGuard to enforce parent SharedBudget, got %+v", dec)
	}
}
