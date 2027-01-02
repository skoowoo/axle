package policy

import (
	"context"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// RepeatFail returns a stateful Policy that tracks consecutive all-error tool
// batches and triggers StopRepeatFail once the exact same failing call repeats
// limit times. It implements runtime.PolicyCloner so concurrent runs stay isolated.
func RepeatFail(limit int) runtime.Policy {
	return &repeatFailPolicy{limit: limit}
}

type repeatFailPolicy struct {
	BasePolicy
	limit             int
	consecutiveErrors int
	lastSig           string
	repeatCount       int
}

func (p *repeatFailPolicy) ClonePolicy() runtime.Policy {
	return &repeatFailPolicy{limit: p.limit}
}

func (p *repeatFailPolicy) OnInput(context.Context) {
	p.consecutiveErrors = 0
	p.lastSig = ""
	p.repeatCount = 0
}

func (p *repeatFailPolicy) AfterTools(ctx context.Context, st runtime.StepState, calls []runtime.ToolCall, blocks []runtime.ContentBlock) runtime.Decision {
	allFailed, failSig := toolBatchErrorSignature(calls, blocks)
	if !allFailed {
		p.OnInput(ctx)
		return runtime.Decision{Action: runtime.DecisionContinue}
	}
	p.consecutiveErrors++
	if failSig == p.lastSig {
		p.repeatCount++
	} else {
		p.lastSig = failSig
		p.repeatCount = 1
	}
	if p.limit > 0 && p.repeatCount >= p.limit {
		runtime.Emit(ctx, runtime.Event{
			Type:      runtime.EventStatus,
			SessionID: st.SessionID,
			Step:      st.Step,
			Status:    fmt.Sprintf("stopped: repeated failing tool call (%d times)", p.repeatCount),
		})
		return runtime.Decision{Action: runtime.DecisionStop, StopReason: runtime.StopRepeatFail}
	}
	return runtime.Decision{Action: runtime.DecisionContinue}
}

func toolBatchErrorSignature(calls []runtime.ToolCall, blocks []runtime.ContentBlock) (bool, string) {
	if len(blocks) == 0 {
		return false, ""
	}
	var parts []string
	for i, b := range blocks {
		if b.ToolResult == nil || !b.ToolResult.IsError {
			return false, ""
		}
		var input string
		if i < len(calls) {
			input = strings.TrimSpace(string(calls[i].Input))
		}
		errMsg := b.ToolResult.TextContent()
		if len(errMsg) > 200 {
			errMsg = errMsg[:runtime.AlignUTF8End(errMsg, 200)]
		}
		parts = append(parts, b.ToolResult.Name+"|"+input+"|"+errMsg)
	}
	return true, strings.Join(parts, "\n")
}
