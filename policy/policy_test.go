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
		snap := runtime.LoopSnapshot{
			Mode: runtime.StepModeNormal,
			Step: 4,
			Budgets: runtime.RunBudgets{
				MaxSteps:           4,
				RepeatFailLimit:    3,
				MaxToolConcurrency: 8,
			},
			Elapsed:               12 * time.Second,
			RepeatFailCount:       2,
			ConsecutiveToolErrors: 3,
			LastBatch: runtime.ToolBatchStats{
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
		snap := runtime.LoopSnapshot{
			Mode: runtime.StepModeWrapUp,
			Step: 3,
			Budgets: runtime.RunBudgets{
				MaxSteps:           2,
				RepeatFailLimit:    3,
				MaxToolConcurrency: 8,
			},
			Elapsed:               5 * time.Second,
			RepeatFailCount:       2,
			ConsecutiveToolErrors: 3,
			LastBatch: runtime.ToolBatchStats{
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
	got := policy.FormatToolBatchNotice(runtime.ToolBatchStats{Calls: 2, Errors: 2, ParallelUsed: 0}, 8)
	want := "Last step: 2 tool calls, 2 errors, parallel used 0 of 8 budget."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := policy.FailureNotice(runtime.LoopSnapshot{
		Mode:            runtime.StepModeNormal,
		RepeatFailCount: 1,
		Budgets:         runtime.RunBudgets{RepeatFailLimit: 3},
	}); got != "" {
		t.Fatalf("expected no repeat-fail warning at 1/3, got %q", got)
	}
}

func TestGuardsReportBudgetsAndEnforceLimits(t *testing.T) {
	ctx := t.Context()

	var b runtime.RunBudgets
	for _, p := range policy.WithGuards(
		policy.MaxSteps(10),
		policy.MaxSteps(4),
		policy.MaxTotalTokens(500),
		policy.MaxDuration(30*time.Second),
		policy.RepeatFail(2),
	) {
		if br, ok := p.(runtime.BudgetReporter); ok {
			br.ReportBudget(&b)
		}
	}
	if b.MaxSteps != 4 || b.MaxTotalTokens != 500 || b.MaxDuration != 30*time.Second || b.RepeatFailLimit != 2 {
		t.Fatalf("unexpected reported budgets: %+v", b)
	}

	plan := runtime.NormalStepPlan("m", runtime.ReasoningMedium)
	if reason, stop := policy.MaxSteps(2).BeforeStep(ctx, runtime.LoopSnapshot{Step: 3}, runtime.LoopControl{}, &plan); stop || reason != "" || plan.TerminalStop != runtime.StopMaxSteps {
		t.Fatalf("expected MaxSteps to set TerminalStop without hard-stopping WrapUp, got reason=%q stop=%v plan=%+v", reason, stop, plan)
	}
	if reason, stop := policy.MaxTotalTokens(100).BeforeStep(ctx, runtime.LoopSnapshot{TotalUsage: runtime.Usage{InputTokens: 60, OutputTokens: 50}}, runtime.LoopControl{}, &plan); !stop || reason != runtime.StopTokenBudget {
		t.Fatalf("expected MaxTotalTokens stop, got reason=%q stop=%v", reason, stop)
	}
	if reason, stop := policy.MaxDuration(time.Second).BeforeStep(ctx, runtime.LoopSnapshot{Elapsed: 2 * time.Second}, runtime.LoopControl{}, &plan); !stop || reason != runtime.StopMaxDuration {
		t.Fatalf("expected MaxDuration stop, got reason=%q stop=%v", reason, stop)
	}
	custom := policy.StopFunc(func(_ context.Context, snap runtime.LoopSnapshot) (bool, runtime.StopReason) {
		return snap.Step >= 5, runtime.StopReason("custom_halt")
	})
	if reason, stop := custom.BeforeStep(ctx, runtime.LoopSnapshot{Step: 5}, runtime.LoopControl{}, &plan); !stop || reason != "custom_halt" {
		t.Fatalf("expected StopFunc custom_halt, got reason=%q stop=%v", reason, stop)
	}
}
