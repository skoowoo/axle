package policy

import (
	"context"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// RepeatFail returns a LoopPolicy that tracks consecutive all-error tool batches
// and triggers StopRepeatFail once the exact same failing call repeats limit times.
func RepeatFail(limit int) runtime.LoopPolicy {
	return repeatFailPolicy{limit: limit}
}

type repeatFailPolicy struct {
	BasePolicy
	limit int
}

func (p repeatFailPolicy) ReportBudget(b *runtime.RunBudgets) {
	if p.limit > 0 && (b.RepeatFailLimit == 0 || p.limit < b.RepeatFailLimit) {
		b.RepeatFailLimit = p.limit
	}
}

func (p repeatFailPolicy) AfterToolBatch(_ context.Context, snap runtime.LoopSnapshot, ctrl runtime.LoopControl, out runtime.ToolBatchOutcome) (runtime.StopReason, bool) {
	if ctrl.Progress == nil {
		return "", false
	}
	allFailed, failSig := toolBatchErrorSignature(out.Calls, out.Blocks)
	if !allFailed {
		ctrl.Progress.ResetErrorCounters()
		return "", false
	}
	ctrl.Progress.ConsecutiveToolErrors++
	if failSig == ctrl.Progress.LastFailSig {
		ctrl.Progress.RepeatFailCount++
	} else {
		ctrl.Progress.LastFailSig = failSig
		ctrl.Progress.RepeatFailCount = 1
	}
	if p.limit > 0 && ctrl.Progress.RepeatFailCount >= p.limit {
		if ctrl.Emit != nil {
			ctrl.Emit(runtime.Event{
				Type:      runtime.EventStatus,
				SessionID: snap.SessionID,
				Step:      ctrl.Progress.Steps,
				Status:    fmt.Sprintf("stopped: repeated failing tool call (%d times)", ctrl.Progress.RepeatFailCount),
			})
		}
		return runtime.StopRepeatFail, true
	}
	return "", false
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
