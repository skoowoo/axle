package policy

import (
	"context"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// MaxSteps returns a LoopPolicy that stops a run after n reasoning steps.
// It sets plan.TerminalStop = StopMaxSteps so a following WrapUp() policy can
// convert eligible sub-agent runs into one tool-less synthesis turn.
func MaxSteps(n int) runtime.LoopPolicy { return maxStepsPolicy{limit: n} }

// MaxTotalTokens returns a LoopPolicy that stops a run once cumulative tokens
// reach limit (and reports the ceiling so runtime enforces it live across sub-agents).
func MaxTotalTokens(limit int) runtime.LoopPolicy { return maxTotalTokensPolicy{limit: limit} }

// MaxDuration returns a LoopPolicy that stops a run once elapsed wall-clock time reaches limit.
func MaxDuration(limit time.Duration) runtime.LoopPolicy { return maxDurationPolicy{limit: limit} }

// StopFunc adapts a custom stop predicate into a LoopPolicy checked before each step.
func StopFunc(fn func(ctx context.Context, snap runtime.LoopSnapshot) (bool, runtime.StopReason)) runtime.LoopPolicy {
	return stopFuncPolicy{fn: fn}
}

// --- Guard Policy Implementations ---

type maxStepsPolicy struct {
	BasePolicy
	limit int
}

func (p maxStepsPolicy) ReportBudget(b *runtime.RunBudgets) {
	if p.limit > 0 && (b.MaxSteps == 0 || p.limit < b.MaxSteps) {
		b.MaxSteps = p.limit
	}
}

func (p maxStepsPolicy) BeforeStep(_ context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, plan *runtime.StepPlan) (runtime.StopReason, bool) {
	if p.limit > 0 && snap.Step > p.limit && plan.TerminalStop == "" {
		plan.TerminalStop = runtime.StopMaxSteps
	}
	return "", false
}

type maxTotalTokensPolicy struct {
	BasePolicy
	limit int
}

func (p maxTotalTokensPolicy) ReportBudget(b *runtime.RunBudgets) {
	if p.limit > 0 && (b.MaxTotalTokens == 0 || p.limit < b.MaxTotalTokens) {
		b.MaxTotalTokens = p.limit
	}
}

func (p maxTotalTokensPolicy) BeforeStep(_ context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, _ *runtime.StepPlan) (runtime.StopReason, bool) {
	if p.limit > 0 && snap.TotalUsage.Total() >= p.limit {
		return runtime.StopTokenBudget, true
	}
	return "", false
}

type maxDurationPolicy struct {
	BasePolicy
	limit time.Duration
}

func (p maxDurationPolicy) ReportBudget(b *runtime.RunBudgets) {
	if p.limit > 0 && (b.MaxDuration == 0 || p.limit < b.MaxDuration) {
		b.MaxDuration = p.limit
	}
}

func (p maxDurationPolicy) BeforeStep(_ context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, _ *runtime.StepPlan) (runtime.StopReason, bool) {
	if p.limit > 0 && snap.Elapsed >= p.limit {
		return runtime.StopMaxDuration, true
	}
	return "", false
}

type stopFuncPolicy struct {
	BasePolicy
	fn func(ctx context.Context, snap runtime.LoopSnapshot) (bool, runtime.StopReason)
}

func (p stopFuncPolicy) BeforeStep(ctx context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, plan *runtime.StepPlan) (runtime.StopReason, bool) {
	if p.fn == nil {
		return "", false
	}
	if stop, reason := p.fn(ctx, snap); stop {
		if reason == runtime.StopMaxSteps {
			plan.TerminalStop = reason
			return "", false
		}
		return reason, true
	}
	return "", false
}
