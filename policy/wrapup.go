package policy

import (
	"context"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// WrapUp returns a LoopPolicy that converts a sub-agent's StopMaxSteps into one
// best-effort, tool-less synthesis turn when the sub-agent stopped mid-tool-loop
// without producing a final text answer and still has token/context headroom.
func WrapUp() runtime.LoopPolicy {
	return wrapUpPolicy{}
}

type wrapUpPolicy struct {
	BasePolicy
}

func (wrapUpPolicy) BeforeStep(ctx context.Context, snap runtime.LoopSnapshot, _ runtime.LoopControl, plan *runtime.StepPlan) (runtime.StopReason, bool) {
	if plan.TerminalStop == "" {
		return "", false
	}
	if plan.TerminalStop != runtime.StopMaxSteps || !snap.SubAgent || ctx.Err() != nil || snap.SubAgentBudgetExceeded {
		return plan.TerminalStop, true
	}
	if len(snap.LastAssistant.ToolCalls()) == 0 && strings.TrimSpace(snap.LastAssistant.Text()) != "" {
		return plan.TerminalStop, true
	}
	if len(snap.Records) == 0 {
		return plan.TerminalStop, true
	}
	*plan = runtime.WrapUpStepPlan(plan.Model, plan.Reasoning, plan.TerminalStop)
	return "", false
}
