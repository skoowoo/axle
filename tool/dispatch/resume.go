package dispatch

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// ResumeBatch resolves the suspended call in req.Checkpoint, executes any
// remaining calls from the same batch, and returns either the completed
// ToolBatchOutcome or a fresh ToolSuspendSignal if another call suspends.
func (d *Dispatcher) ResumeBatch(ctx context.Context, req runtime.ToolResumeRequest) (runtime.ToolBatchOutcome, *runtime.ToolSuspendSignal, error) {
	cp := req.Checkpoint
	if cp == nil {
		return runtime.ToolBatchOutcome{}, nil, errors.New("dispatch: resume checkpoint is required")
	}
	in := req.Input
	dReq := req.Dispatch

	completedMap := make(map[string]runtime.ToolResult, len(cp.CompletedResults)+1+len(cp.RemainingCalls))
	completedList := append([]runtime.ToolResult(nil), cp.CompletedResults...)
	for _, r := range cp.CompletedResults {
		completedMap[r.ToolCallID] = r
	}
	batchParallel := cp.ParallelUsed

	makeReSuspend := func(sig *runtime.ToolSuspendSignal) *runtime.ToolSuspendSignal {
		allCompleted := append([]runtime.ToolResult(nil), completedList...)
		allCompleted = append(allCompleted, sig.Completed...)
		return &runtime.ToolSuspendSignal{
			Kind:          sig.Kind,
			Call:          sig.Call,
			Err:           sig.Err,
			Completed:     allCompleted,
			Remaining:     sig.Remaining,
			OriginalOrder: cp.OriginalOrder,
			ParallelUsed:  max(batchParallel, sig.ParallelUsed),
		}
	}

	// 1. Resolve the suspended call itself.
	var resolved runtime.ToolResult
	switch {
	case in.ToolResult != nil:
		resolved = d.truncateResult(cp.Action.ToolCall.Name, *in.ToolResult)
		if resolved.ToolCallID == "" {
			resolved.ToolCallID = cp.Action.ToolCall.ID
		}
		if resolved.Name == "" {
			resolved.Name = cp.Action.ToolCall.Name
		}
		if batchParallel < 1 {
			batchParallel = 1
		}
		emitEvent(dReq.Emit, runtime.Event{
			Type:       runtime.EventToolEnd,
			SessionID:  dReq.SessionID,
			Step:       dReq.Step,
			ToolResult: &resolved,
		})
	case cp.Action.Kind == runtime.SuspendKindApproval && in.Approved == nil:
		return runtime.ToolBatchOutcome{}, nil, errors.New("dispatch: approval resume requires Approved")
	case cp.Action.Kind == runtime.SuspendKindApproval && !*in.Approved:
		reason := strings.TrimSpace(in.RejectReason)
		if reason == "" {
			reason = "tool call rejected by approver"
		}
		resolved = runtime.ToolResult{
			ToolCallID: cp.Action.ToolCall.ID,
			Name:       cp.Action.ToolCall.Name,
			Content:    reason,
			IsError:    true,
		}
		emitEvent(dReq.Emit, runtime.Event{
			Type:       runtime.EventToolEnd,
			SessionID:  dReq.SessionID,
			Step:       dReq.Step,
			ToolResult: &resolved,
		})
	default:
		var execErr error
		resolved, execErr = d.executeToolApproved(ctx, dReq, cp.Action.ToolCall)
		if execErr != nil {
			var isusp *internalSuspend
			if errors.As(execErr, &isusp) {
				return runtime.ToolBatchOutcome{}, makeReSuspend(&runtime.ToolSuspendSignal{
					Kind:          isusp.Kind,
					Call:          cp.Action.ToolCall,
					Err:           isusp.Err,
					Remaining:     cp.RemainingCalls,
					OriginalOrder: cp.OriginalOrder,
					ParallelUsed:  batchParallel,
				}), nil
			}
			return runtime.ToolBatchOutcome{}, nil, execErr
		}
		if batchParallel < 1 {
			batchParallel = 1
		}
	}
	completedMap[resolved.ToolCallID] = resolved
	completedList = append(completedList, resolved)

	// 2. Run any remaining tool calls from the same batch.
	var remErr error
	if len(cp.RemainingCalls) > 0 {
		dReq.Calls = cp.RemainingCalls
		remOutcome, suspSig, err := d.ExecuteBatch(ctx, dReq)
		if suspSig != nil {
			return runtime.ToolBatchOutcome{}, makeReSuspend(suspSig), nil
		}
		batchParallel = max(batchParallel, remOutcome.Stats.ParallelUsed)
		for _, b := range remOutcome.Blocks {
			if b.ToolResult != nil {
				completedMap[b.ToolResult.ToolCallID] = *b.ToolResult
				completedList = append(completedList, *b.ToolResult)
			}
		}
		remErr = err
	}

	resultBlocks := orderToolResultBlocks(completedMap, cp.OriginalOrder)
	outcome := buildToolBatchOutcome(req.AssistantCalls, resultBlocks, batchParallel)
	if remErr != nil {
		return outcome, nil, remErr
	}
	return outcome, nil, nil
}
