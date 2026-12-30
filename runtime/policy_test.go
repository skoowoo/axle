package runtime

import (
	"strings"
	"testing"
	"time"
)

func TestBuiltinLoopNoticesByMode(t *testing.T) {
	t.Run("normal mode combines state, budget, and failure notice", func(t *testing.T) {
		snap := loopSnapshot{
			Mode: stepModeNormal,
			Step: 4,
			Budgets: runBudgets{
				maxSteps:           4,
				repeatFailLimit:    3,
				maxToolConcurrency: 8,
			},
			Elapsed:               12 * time.Second,
			RepeatFailCount:       2,
			ConsecutiveToolErrors: 3,
			LastBatch: toolBatchStats{
				calls:        3,
				errors:       1,
				parallelUsed: 2,
			},
		}
		var parts []string
		for _, fn := range builtinLoopNotices {
			if s := strings.TrimSpace(fn(snap)); s != "" {
				parts = append(parts, s)
			}
		}
		got := wrapSystemReminder(parts)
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
		snap := loopSnapshot{
			Mode: stepModeWrapUp,
			Step: 3,
			Budgets: runBudgets{
				maxSteps:           2,
				repeatFailLimit:    3,
				maxToolConcurrency: 8,
			},
			Elapsed:               5 * time.Second,
			RepeatFailCount:       2,
			ConsecutiveToolErrors: 3,
			LastBatch: toolBatchStats{
				calls:        1,
				errors:       1,
				parallelUsed: 1,
			},
		}
		var parts []string
		for _, fn := range builtinLoopNotices {
			if s := strings.TrimSpace(fn(snap)); s != "" {
				parts = append(parts, s)
			}
		}
		got := wrapSystemReminder(parts)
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

func TestToolBatchStatsNoticeZeroParallelWhenDenied(t *testing.T) {
	got := (toolBatchStats{calls: 2, errors: 2, parallelUsed: 0}).notice(8)
	want := "Last step: 2 tool calls, 2 errors, parallel used 0 of 8 budget."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
