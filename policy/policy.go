// Package policy implements Axle's unified loop governance subsystem:
// declarative execution budgets/stop guards (MaxSteps, MaxTotalTokens,
// MaxDuration, RepeatFail, StopFunc), sub-agent wrap-up transitions, and
// built-in ephemeral loop notices plugged into runtime's explicit state machine.
package policy

import (
	"context"

	"github.com/skoowoo/axle/runtime"
)

const (
	DefaultMaxSteps        = 64
	DefaultRepeatFailLimit = 3
)

// BasePolicy is an embeddable no-op runtime.LoopPolicy so concrete policies
// only implement the lifecycle hook(s) they participate in.
type BasePolicy struct{}

func (BasePolicy) BeforeStep(context.Context, runtime.LoopSnapshot, runtime.LoopControl, *runtime.StepPlan) (runtime.StopReason, bool) {
	return "", false
}

func (BasePolicy) AfterToolBatch(context.Context, runtime.LoopSnapshot, runtime.LoopControl, runtime.ToolBatchOutcome) (runtime.StopReason, bool) {
	return "", false
}

func (BasePolicy) OnFinishCandidate(context.Context, runtime.LoopSnapshot, runtime.LoopControl) (bool, error) {
	return false, nil
}

// DefaultGuards returns Axle's default execution guards: MaxSteps(64) and RepeatFail(3).
func DefaultGuards() []runtime.LoopPolicy {
	return []runtime.LoopPolicy{
		MaxSteps(DefaultMaxSteps),
		RepeatFail(DefaultRepeatFailLimit),
	}
}

// WithGuards composes custom stop/budget guards ahead of WrapUp() and Notices()
// so sub-agent wrap-up conversion and built-in loop notices see the active budgets.
func WithGuards(guards ...runtime.LoopPolicy) []runtime.LoopPolicy {
	out := make([]runtime.LoopPolicy, 0, len(guards)+2)
	for _, g := range guards {
		if g != nil {
			out = append(out, g)
		}
	}
	out = append(out, WrapUp(), Notices())
	return out
}

// DefaultPolicies returns Axle's standard built-in loop policy chain:
// MaxSteps(64), RepeatFail(3), WrapUp(), and Notices().
func DefaultPolicies() []runtime.LoopPolicy {
	return WithGuards(DefaultGuards()...)
}
