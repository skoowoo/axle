package policy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// Notice computes one optional ephemeral notice string from a read-only LoopSnapshot.
// Returning "" omits the notice for the current step.
type Notice func(runtime.LoopSnapshot) string

// DefaultNotices returns Axle's ordered built-in loop notices.
func DefaultNotices() []Notice {
	return []Notice{
		RunStateNotice,
		StepBudgetNotice,
		FailureNotice,
		WrapUpNotice,
	}
}

// Notices returns a LoopPolicy that evaluates DefaultNotices (followed by any extra
// notices) during phasePlan and appends non-empty outputs to StepPlan.Reminders.
func Notices(extra ...Notice) runtime.LoopPolicy {
	list := DefaultNotices()
	for _, n := range extra {
		if n != nil {
			list = append(list, n)
		}
	}
	return noticePolicy{notices: list}
}

// RunStateNotice reports current step progress, elapsed time, and previous-step tool stats.
func RunStateNotice(snap runtime.LoopSnapshot) string {
	var b strings.Builder
	elapsedText := formatElapsed(snap.Elapsed)
	switch {
	case snap.Mode == runtime.StepModeWrapUp && snap.Budgets.MaxSteps > 0:
		fmt.Fprintf(&b, "Run state: final wrap-up (step limit %d reached). Elapsed %s.", snap.Budgets.MaxSteps, elapsedText)
	case snap.Mode == runtime.StepModeWrapUp:
		fmt.Fprintf(&b, "Run state: final wrap-up. Elapsed %s.", elapsedText)
	case snap.Step <= 0:
		// No step number to report.
	case snap.Budgets.MaxSteps > 0:
		remaining := max(snap.Budgets.MaxSteps-snap.Step, 0)
		fmt.Fprintf(&b, "Run state: step %d of %d (%d remaining). Elapsed %s.", snap.Step, snap.Budgets.MaxSteps, remaining, elapsedText)
	default:
		fmt.Fprintf(&b, "Run state: step %d. Elapsed %s.", snap.Step, elapsedText)
	}
	if last := FormatToolBatchNotice(snap.LastBatch, snap.Budgets.MaxToolConcurrency); last != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(last)
	}
	return b.String()
}

// StepBudgetNotice emits convergence warnings as the step count nears MaxSteps.
func StepBudgetNotice(snap runtime.LoopSnapshot) string {
	if snap.Mode != runtime.StepModeNormal {
		return ""
	}
	step, maxSteps := snap.Step, snap.Budgets.MaxSteps
	if maxSteps <= 1 || step <= 0 || step > maxSteps {
		return ""
	}
	if step == maxSteps {
		return fmt.Sprintf("Step budget notice: this is the final step (%d of %d). Do not call any more tools; deliver your complete, concise final answer now based on everything gathered so far.", step, maxSteps)
	}
	if maxSteps >= 4 && step == maxSteps-1 {
		return fmt.Sprintf("Step budget notice: this is step %d of %d (1 step remaining after this). Finish any final verification now and prepare to present your complete final answer on the next step.", step, maxSteps)
	}
	if maxSteps >= 16 && step == maxSteps-4 {
		return fmt.Sprintf("Step budget notice: this is step %d of %d (4 steps remaining). Start converging: avoid repeating already-verified checks, wrap up remaining verification, and prepare your final answer.", step, maxSteps)
	}
	return ""
}

// FailureNotice warns before hitting RepeatFailLimit or on every 3rd consecutive failing step.
func FailureNotice(snap runtime.LoopSnapshot) string {
	if snap.Mode != runtime.StepModeNormal {
		return ""
	}
	if limit := snap.Budgets.RepeatFailLimit; limit >= 2 && snap.RepeatFailCount == limit-1 {
		return fmt.Sprintf("Failure repetition notice: the exact same failing tool call has failed %d consecutive times; repeating it once more will reach the repeat-fail limit (%d) and stop this run.", snap.RepeatFailCount, limit)
	}
	if n := snap.ConsecutiveToolErrors; n >= 3 && n%3 == 0 {
		return fmt.Sprintf("Consecutive failure notice: tool calls have failed %d steps in a row. Pause to check the root cause and consider a different approach before retrying.", n)
	}
	return ""
}

// WrapUpNotice instructs a sub-agent during a tool-less wrap-up step to synthesize
// a concise final answer from gathered evidence.
func WrapUpNotice(snap runtime.LoopSnapshot) string {
	if snap.Mode != runtime.StepModeWrapUp {
		return ""
	}
	return "Step limit reached. Tools are now disabled. Synthesize and return the most complete, concise final answer you can based solely on the information already gathered."
}

// FormatToolBatchNotice formats factual previous-step tool execution metrics.
func FormatToolBatchNotice(s runtime.ToolBatchStats, parallelBudget int) string {
	if s.Calls <= 0 {
		return ""
	}
	if parallelBudget <= 0 {
		parallelBudget = runtime.DefaultMaxToolConcurrency
	}
	callWord := "tool calls"
	if s.Calls == 1 {
		callWord = "tool call"
	}
	errWord := "errors"
	if s.Errors == 1 {
		errWord = "error"
	}
	used := max(s.ParallelUsed, 0)
	return fmt.Sprintf("Last step: %d %s, %d %s, parallel used %d of %d budget.",
		s.Calls, callWord, s.Errors, errWord, used, parallelBudget)
}

type noticePolicy struct {
	BasePolicy
	notices []Notice
}

func (p noticePolicy) BeforeStep(_ context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, plan *runtime.StepPlan) (runtime.StopReason, bool) {
	if plan.TerminalStop != "" && plan.Mode != runtime.StepModeWrapUp {
		return "", false
	}
	for _, fn := range p.notices {
		if text := strings.TrimSpace(fn(snap)); text != "" {
			plan.Reminders = append(plan.Reminders, text)
		}
	}
	return "", false
}

func formatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	h := int(d / time.Hour)
	m := int(d/time.Minute) % 60
	s := int(d/time.Second) % 60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%dm%ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm%ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}
