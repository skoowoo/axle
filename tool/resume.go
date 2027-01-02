package tool

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// ResumeBatch resolves the suspended call in pending, executes any remaining
// calls from the same batch, and returns either the completed BatchResult or
// a fresh PendingBatch if another call suspends.
func (r *Runner) ResumeBatch(
	ctx context.Context,
	step int,
	pending *runtime.PendingBatch,
	dec runtime.ResumeDecision,
	assistantCalls []runtime.ToolCall,
) (runtime.BatchResult, error) {
	if pending == nil {
		return runtime.BatchResult{}, errors.New("tool: pending batch is required")
	}
	var tools map[string]runtime.Tool
	if r.cfg.Resolve != nil {
		var err error
		_, tools, err = r.cfg.Resolve(ctx, step)
		if err != nil {
			return runtime.BatchResult{}, err
		}
	}

	completedMap := make(map[string]runtime.ToolResult, len(pending.Completed)+1+len(pending.Remaining))
	completedList := append([]runtime.ToolResult(nil), pending.Completed...)
	for _, res := range pending.Completed {
		completedMap[res.ToolCallID] = res
	}
	batchParallel := pending.ParallelUsed

	makeReSuspend := func(next *runtime.PendingBatch) *runtime.PendingBatch {
		allCompleted := append([]runtime.ToolResult(nil), completedList...)
		allCompleted = append(allCompleted, next.Completed...)
		return &runtime.PendingBatch{
			Action:        next.Action,
			Completed:     allCompleted,
			Remaining:     next.Remaining,
			ApprovedIDs:   next.ApprovedIDs,
			OriginalOrder: pending.OriginalOrder,
			ParallelUsed:  max(batchParallel, next.ParallelUsed),
		}
	}

	preApproved := make(map[string]bool, len(pending.ApprovedIDs))
	for _, id := range pending.ApprovedIDs {
		preApproved[id] = true
	}

	// 1. Resolve the suspended call itself.
	var resolved runtime.ToolResult
	switch {
	case dec.ToolResult != nil:
		resolved = r.truncateResult(pending.Action.ToolCall.Name, *dec.ToolResult)
		if resolved.ToolCallID == "" {
			resolved.ToolCallID = pending.Action.ToolCall.ID
		}
		if resolved.Name == "" {
			resolved.Name = pending.Action.ToolCall.Name
		}
		if batchParallel < 1 {
			batchParallel = 1
		}
		runtime.Emit(ctx, runtime.Event{
			Type:       runtime.EventToolEnd,
			Step:       step,
			ToolResult: &resolved,
		})
	case pending.Action.Kind == runtime.SuspendKindTool:
		return runtime.BatchResult{}, errors.New("tool: tool suspension resume requires ToolResult")
	case pending.Action.Kind == runtime.SuspendKindApproval && dec.Approved == nil:
		return runtime.BatchResult{}, errors.New("tool: approval resume requires Approved")
	case pending.Action.Kind == runtime.SuspendKindApproval && !*dec.Approved:
		reason := strings.TrimSpace(dec.RejectReason)
		if reason == "" {
			reason = "tool call rejected by approver"
		}
		resolved = runtime.ToolResult{
			ToolCallID: pending.Action.ToolCall.ID,
			Name:       pending.Action.ToolCall.Name,
			Content:    reason,
			IsError:    true,
		}
		runtime.Emit(ctx, runtime.Event{
			Type:       runtime.EventToolEnd,
			Step:       step,
			ToolResult: &resolved,
		})
	default:
		var isusp *internalSuspend
		resolved, isusp = r.executeToolApproved(ctx, step, tools, pending.Action.ToolCall)
		if isusp != nil {
			next := makePendingBatch(
				pending.Action.AssistantMsgID,
				isusp,
				pending.Action.ToolCall,
				nil,
				pending.Remaining,
				pending.ApprovedIDs,
				pending.OriginalOrder,
				batchParallel,
			)
			return runtime.BatchResult{Pending: makeReSuspend(next)}, nil
		}
		if batchParallel < 1 {
			batchParallel = 1
		}
	}
	completedMap[resolved.ToolCallID] = resolved
	completedList = append(completedList, resolved)

	// 2. Execute remaining calls from the same batch.
	var remErr error
	if len(pending.Remaining) > 0 {
		remRes, err := r.executeBatch(ctx, step, pending.Action.AssistantMsgID, tools, pending.Remaining, preApproved)
		if remRes.Pending != nil {
			return runtime.BatchResult{Pending: makeReSuspend(remRes.Pending)}, nil
		}
		batchParallel = max(batchParallel, remRes.Stats.ParallelUsed)
		for _, b := range remRes.Blocks {
			if b.ToolResult != nil {
				completedMap[b.ToolResult.ToolCallID] = *b.ToolResult
				completedList = append(completedList, *b.ToolResult)
			}
		}
		remErr = err
	}

	resultBlocks := orderToolResultBlocks(completedMap, pending.OriginalOrder)
	outcome := buildBatchResult(assistantCalls, resultBlocks, batchParallel)
	if remErr != nil {
		return outcome, remErr
	}
	return outcome, nil
}
