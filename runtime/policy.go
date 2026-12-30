package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// runBudgets is the immutable per-Agent execution budget snapshot extracted once
// in Agent.fillDefaults from the composed StopCondition and concurrency config.
type runBudgets struct {
	maxSteps           int
	maxTotalTokens     int
	maxDuration        time.Duration
	repeatFailLimit    int
	maxToolConcurrency int
}

// toolBatchStats captures factual execution metrics produced by dispatchTools
// (and phaseResumeTools) for a single completed tool batch.
type toolBatchStats struct {
	calls        int
	errors       int
	parallelUsed int
}

func (s toolBatchStats) notice(parallelBudget int) string {
	if s.calls <= 0 {
		return ""
	}
	if parallelBudget <= 0 {
		parallelBudget = DefaultMaxToolConcurrency
	}
	callWord := "tool calls"
	if s.calls == 1 {
		callWord = "tool call"
	}
	errWord := "errors"
	if s.errors == 1 {
		errWord = "error"
	}
	used := s.parallelUsed
	if used < 0 {
		used = 0
	}
	return fmt.Sprintf("Last step: %d %s, %d %s, parallel used %d of %d budget.",
		s.calls, callWord, s.errors, errWord, used, parallelBudget)
}

// toolBatchOutcome is the single structured handoff from tool execution
// (dispatchTools or phaseResumeTools) back into phaseSettleTools.
type toolBatchOutcome struct {
	calls     []ToolCall
	blocks    []ContentBlock
	stats     toolBatchStats
	allFailed bool
	failSig   string
}

func buildToolBatchOutcome(calls []ToolCall, blocks []ContentBlock, parallelUsed int) toolBatchOutcome {
	errCount := 0
	for _, b := range blocks {
		if b.ToolResult != nil && b.ToolResult.IsError {
			errCount++
		}
	}
	callCount := len(calls)
	if callCount == 0 {
		callCount = len(blocks)
	}
	if callCount == 0 || parallelUsed < 0 {
		parallelUsed = 0
	}
	allFailed, failSig := toolBatchErrorSignature(calls, blocks)
	return toolBatchOutcome{
		calls:  calls,
		blocks: blocks,
		stats: toolBatchStats{
			calls:        callCount,
			errors:       errCount,
			parallelUsed: parallelUsed,
		},
		allFailed: allFailed,
		failSig:   failSig,
	}
}

// loopProgress holds the mutable per-run progress tracked across steps and
// checkpointed across Suspend/Resume.
type loopProgress struct {
	steps                 int
	totalUsage            Usage
	consecutiveToolErrors int
	lastFailSig           string
	repeatFailCount       int
	lastBatch             toolBatchStats
}

func (p *loopProgress) resetErrorCounters() {
	p.consecutiveToolErrors = 0
	p.lastFailSig = ""
	p.repeatFailCount = 0
}

func (p *loopProgress) clearLastBatch() {
	p.lastBatch = toolBatchStats{}
}

// stepMode distinguishes normal reasoning steps from terminal tool-less wrap-up steps.
type stepMode int

const (
	stepModeNormal stepMode = iota
	stepModeWrapUp
)

// stepPlan declares how one phaseCallModel execution should run.
// Policies in phasePlan may inspect or adjust the plan (reminders, tools, or
// future per-step model/reasoning selection).
type stepPlan struct {
	mode                  stepMode
	model                 string
	reasoning             ReasoningEffort
	disableTools          bool
	skipCompact           bool
	skipHostStepReminders bool
	bestEffort            bool
	terminalStop          StopReason
	reminders             []string
}

func normalStepPlan(model string, reasoning ReasoningEffort) stepPlan {
	return stepPlan{
		mode:      stepModeNormal,
		model:     model,
		reasoning: reasoning,
	}
}

func wrapUpStepPlan(model string, reasoning ReasoningEffort, terminalStop StopReason) stepPlan {
	return stepPlan{
		mode:                  stepModeWrapUp,
		model:                 model,
		reasoning:             reasoning,
		disableTools:          true,
		skipCompact:           true,
		skipHostStepReminders: true,
		bestEffort:            true,
		terminalStop:          terminalStop,
	}
}

// loopSnapshot is a read-only view of the loop state for pure policies and notices.
type loopSnapshot struct {
	Mode                  stepMode
	Step                  int
	Budgets               runBudgets
	Elapsed               time.Duration
	TotalUsage            Usage
	ConsecutiveToolErrors int
	RepeatFailCount       int
	LastBatch             toolBatchStats
	SubAgent              bool
}

// loopPolicy defines optional strategy hooks plugged into the three explicit
// policy injection points in loop.run:
//   - beforeStep        (phasePlan):        inject reminders, adjust compute, or stop
//   - afterToolBatch    (phaseSettleTools): observe batch outcomes, soft-intervene, or stop
//   - onFinishCandidate (phaseCheckFinish): allow exit or inject rework feedback and continue
type loopPolicy struct {
	beforeStep        func(ctx context.Context, l *loop, plan *stepPlan) (StopReason, bool)
	afterToolBatch    func(ctx context.Context, l *loop, out toolBatchOutcome) (StopReason, bool)
	onFinishCandidate func(ctx context.Context, l *loop) (continueLoop bool, err error)
}

type loopNotice func(loopSnapshot) string

// defaultLoopPolicies holds built-in loop strategies executed at the state
// machine's explicit policy hooks (core flow guards such as StopCondition,
// WrapUp transition, and Steer queues stay directly visible in loop.run).
var defaultLoopPolicies = []loopPolicy{
	builtinNoticePolicy(),
	repeatFailPolicy(),
}

var builtinLoopNotices = []loopNotice{
	runStateNotice,
	stepBudgetNotice,
	failureNotice,
	wrapUpNotice,
}

func builtinNoticePolicy() loopPolicy {
	return loopPolicy{
		beforeStep: func(_ context.Context, l *loop, plan *stepPlan) (StopReason, bool) {
			snap := l.snapshotForNextStep(plan.mode)
			for _, notice := range builtinLoopNotices {
				if text := strings.TrimSpace(notice(snap)); text != "" {
					plan.reminders = append(plan.reminders, text)
				}
			}
			return "", false
		},
	}
}

func repeatFailPolicy() loopPolicy {
	return loopPolicy{
		afterToolBatch: func(ctx context.Context, l *loop, out toolBatchOutcome) (StopReason, bool) {
			if !out.allFailed {
				l.progress.resetErrorCounters()
				return "", false
			}
			l.progress.consecutiveToolErrors++
			if out.failSig == l.progress.lastFailSig {
				l.progress.repeatFailCount++
			} else {
				l.progress.lastFailSig = out.failSig
				l.progress.repeatFailCount = 1
			}
			if stop, reason := l.agent.stopCondition.ShouldStop(ctx, l.stopState()); stop && reason == StopRepeatFail {
				l.agent.emit(ctx, Event{
					Type:      EventStatus,
					SessionID: l.sessionID,
					Step:      l.progress.steps,
					Status:    fmt.Sprintf("stopped: repeated failing tool call (%d times)", l.progress.repeatFailCount),
				})
				return StopRepeatFail, true
			}
			return "", false
		},
	}
}

func runStateNotice(snap loopSnapshot) string {
	var b strings.Builder
	elapsedText := formatElapsed(snap.Elapsed)
	switch {
	case snap.Mode == stepModeWrapUp && snap.Budgets.maxSteps > 0:
		fmt.Fprintf(&b, "Run state: final wrap-up (step limit %d reached). Elapsed %s.", snap.Budgets.maxSteps, elapsedText)
	case snap.Mode == stepModeWrapUp:
		fmt.Fprintf(&b, "Run state: final wrap-up. Elapsed %s.", elapsedText)
	case snap.Step <= 0:
		// No step number to report.
	case snap.Budgets.maxSteps > 0:
		remaining := max(snap.Budgets.maxSteps-snap.Step, 0)
		fmt.Fprintf(&b, "Run state: step %d of %d (%d remaining). Elapsed %s.", snap.Step, snap.Budgets.maxSteps, remaining, elapsedText)
	default:
		fmt.Fprintf(&b, "Run state: step %d. Elapsed %s.", snap.Step, elapsedText)
	}
	if last := snap.LastBatch.notice(snap.Budgets.maxToolConcurrency); last != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(last)
	}
	return b.String()
}

func stepBudgetNotice(snap loopSnapshot) string {
	if snap.Mode != stepModeNormal {
		return ""
	}
	step, maxSteps := snap.Step, snap.Budgets.maxSteps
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

func failureNotice(snap loopSnapshot) string {
	if snap.Mode != stepModeNormal {
		return ""
	}
	if limit := snap.Budgets.repeatFailLimit; limit >= 2 && snap.RepeatFailCount == limit-1 {
		return fmt.Sprintf("Failure repetition notice: the exact same failing tool call has failed %d consecutive times; repeating it once more will reach the repeat-fail limit (%d) and stop this run.", snap.RepeatFailCount, limit)
	}
	if n := snap.ConsecutiveToolErrors; n >= 3 && n%3 == 0 {
		return fmt.Sprintf("Consecutive failure notice: tool calls have failed %d steps in a row. Pause to check the root cause and consider a different approach before retrying.", n)
	}
	return ""
}

func wrapUpNotice(snap loopSnapshot) string {
	if snap.Mode != stepModeWrapUp {
		return ""
	}
	return "Step limit reached. Tools are now disabled. Synthesize and return the most complete, concise final answer you can based solely on the information already gathered."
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

func wrapSystemReminder(parts []string) string {
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	return "<system-reminder>\n" + strings.Join(cleaned, "\n\n") + "\n</system-reminder>"
}
