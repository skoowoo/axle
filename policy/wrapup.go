package policy

import (
	"context"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// WrapUp returns a Policy that converts a StopMaxSteps decision into one
// best-effort, tool-less synthesis turn when the run stopped mid-tool-loop
// without producing a final text answer and still has token budget headroom.
func WrapUp() runtime.Policy {
	return wrapUpPolicy{}
}

type wrapUpPolicy struct {
	BasePolicy
}

func (wrapUpPolicy) maybeConvert(ctx context.Context, st runtime.StepState, prior runtime.Decision) runtime.Decision {
	if prior.StopReason != runtime.StopMaxSteps || ctx.Err() != nil {
		return prior
	}
	if parent := SharedBudgetFromContext(ctx); parent != nil && parent.Exceeded() {
		return prior
	}
	if len(st.LastAssistant.ToolCalls()) == 0 && strings.TrimSpace(st.LastAssistant.Text()) != "" {
		return prior
	}
	if !st.HasHistory {
		return prior
	}
	return runtime.Decision{
		Action:     runtime.DecisionFinalTurn,
		StopReason: runtime.StopMaxSteps,
	}
}
