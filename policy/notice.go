package policy

import (
	"fmt"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// NoticeSnapshot carries read-only loop progress and policy budgets to Notice functions.
type NoticeSnapshot struct {
	Step                  int
	MaxSteps              int
	Elapsed               time.Duration
	LastBatch             runtime.BatchStats
	MaxToolConcurrency    int
	ConsecutiveToolErrors int
	RepeatFailCount       int
	RepeatFailLimit       int
	WrapUp                bool
}

// Notice computes one optional ephemeral notice string from a NoticeSnapshot.
type Notice func(NoticeSnapshot) string

// DefaultNotices returns Axle's ordered built-in loop notices.
func DefaultNotices() []Notice {
	return []Notice{
		RunStateNotice,
		StepBudgetNotice,
		FailureNotice,
		WrapUpNotice,
	}
}

// Notices returns a Policy that evaluates DefaultNotices (followed by any extra
// notices) before each model step and attaches non-empty outputs to Decision.Reminder.
func Notices(extra ...Notice) runtime.Policy {
	list := DefaultNotices()
	for _, n := range extra {
		if n != nil {
			list = append(list, n)
		}
	}
	return &noticePolicy{notices: list}
}

func RunStateNotice(snap NoticeSnapshot) string {
	var b strings.Builder
	elapsedText := formatElapsed(snap.Elapsed)
	switch {
	case snap.WrapUp && snap.MaxSteps > 0:
		fmt.Fprintf(&b, "Run state: final wrap-up (step limit %d reached). Elapsed %s.", snap.MaxSteps, elapsedText)
	case snap.WrapUp:
		fmt.Fprintf(&b, "Run state: final wrap-up. Elapsed %s.", elapsedText)
	case snap.Step <= 0:
	case snap.MaxSteps > 0:
		remaining := max(snap.MaxSteps-snap.Step, 0)
		fmt.Fprintf(&b, "Run state: step %d of %d (%d remaining). Elapsed %s.", snap.Step, snap.MaxSteps, remaining, elapsedText)
	default:
		fmt.Fprintf(&b, "Run state: step %d. Elapsed %s.", snap.Step, elapsedText)
	}
	if last := FormatToolBatchNotice(snap.LastBatch, snap.MaxToolConcurrency); last != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(last)
	}
	return b.String()
}

func StepBudgetNotice(snap NoticeSnapshot) string {
	if snap.WrapUp {
		return ""
	}
	step, maxSteps := snap.Step, snap.MaxSteps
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

func FailureNotice(snap NoticeSnapshot) string {
	if snap.WrapUp {
		return ""
	}
	if limit := snap.RepeatFailLimit; limit >= 2 && snap.RepeatFailCount == limit-1 {
		return fmt.Sprintf("Failure repetition notice: the exact same failing tool call has failed %d consecutive times; repeating it once more will reach the repeat-fail limit (%d) and stop this run.", snap.RepeatFailCount, limit)
	}
	if n := snap.ConsecutiveToolErrors; n >= 3 && n%3 == 0 {
		return fmt.Sprintf("Consecutive failure notice: tool calls have failed %d steps in a row. Pause to check the root cause and consider a different approach before retrying.", n)
	}
	return ""
}

func WrapUpNotice(snap NoticeSnapshot) string {
	if !snap.WrapUp {
		return ""
	}
	return "Step limit reached. Tools are now disabled. Synthesize and return the most complete, concise final answer you can based solely on the information already gathered."
}

func FormatToolBatchNotice(s runtime.BatchStats, parallelBudget int) string {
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
	meta    budgetSnapshot
}

func (p *noticePolicy) ClonePolicy() runtime.Policy {
	cp := *p
	cp.meta = budgetSnapshot{}
	return &cp
}

func (p *noticePolicy) build(st runtime.StepState, wrapUp bool) string {
	snap := NoticeSnapshot{
		Step:               st.Step,
		MaxSteps:           p.meta.maxSteps,
		Elapsed:            st.Elapsed,
		LastBatch:          st.LastBatch,
		MaxToolConcurrency: p.meta.maxConcurrency,
		RepeatFailLimit:    p.meta.repeatLimit,
		WrapUp:             wrapUp,
	}
	if p.meta.failTracker != nil {
		snap.ConsecutiveToolErrors = p.meta.failTracker.consecutiveErrors
		snap.RepeatFailCount = p.meta.failTracker.repeatCount
	}
	var parts []string
	for _, fn := range p.notices {
		if text := strings.TrimSpace(fn(snap)); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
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
