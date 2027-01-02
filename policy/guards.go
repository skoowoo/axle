package policy

import (
	"context"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// MaxSteps returns a Policy that stops a run after n reasoning steps.
func MaxSteps(n int) runtime.Policy { return maxStepsPolicy{limit: n} }

// MaxTotalTokens returns a Policy that stops a run once cumulative tokens reach limit.
func MaxTotalTokens(limit int) runtime.Policy { return maxTotalTokensPolicy{limit: limit} }

// MaxDuration returns a Policy that stops a run once elapsed wall-clock time reaches limit.
func MaxDuration(limit time.Duration) runtime.Policy { return maxDurationPolicy{limit: limit} }

// StopFunc adapts a custom stop predicate into a Policy checked before each model step.
func StopFunc(fn func(ctx context.Context, st runtime.StepState) (bool, runtime.StopReason)) runtime.Policy {
	return stopFuncPolicy{fn: fn}
}

type maxStepsPolicy struct {
	BasePolicy
	limit int
}

func (p maxStepsPolicy) BeforeModel(_ context.Context, st runtime.StepState) runtime.Decision {
	if p.limit > 0 && st.Step > p.limit {
		return runtime.Decision{Action: runtime.DecisionStop, StopReason: runtime.StopMaxSteps}
	}
	return runtime.Decision{Action: runtime.DecisionContinue}
}

type maxTotalTokensPolicy struct {
	BasePolicy
	limit int
}

func (p maxTotalTokensPolicy) BeforeModel(_ context.Context, st runtime.StepState) runtime.Decision {
	if p.limit > 0 && st.TotalUsage.Total() >= p.limit {
		return runtime.Decision{Action: runtime.DecisionStop, StopReason: runtime.StopTokenBudget}
	}
	return runtime.Decision{Action: runtime.DecisionContinue}
}

type maxDurationPolicy struct {
	BasePolicy
	limit time.Duration
}

func (p maxDurationPolicy) BeforeModel(_ context.Context, st runtime.StepState) runtime.Decision {
	if p.limit > 0 && st.Elapsed >= p.limit {
		return runtime.Decision{Action: runtime.DecisionStop, StopReason: runtime.StopMaxDuration}
	}
	return runtime.Decision{Action: runtime.DecisionContinue}
}

type stopFuncPolicy struct {
	BasePolicy
	fn func(ctx context.Context, st runtime.StepState) (bool, runtime.StopReason)
}

func (p stopFuncPolicy) BeforeModel(ctx context.Context, st runtime.StepState) runtime.Decision {
	if p.fn == nil {
		return runtime.Decision{Action: runtime.DecisionContinue}
	}
	if stop, reason := p.fn(ctx, st); stop {
		return runtime.Decision{Action: runtime.DecisionStop, StopReason: reason}
	}
	return runtime.Decision{Action: runtime.DecisionContinue}
}
