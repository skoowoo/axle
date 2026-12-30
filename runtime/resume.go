package runtime

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
)

type resumeSpec struct {
	cp    *SuspendCheckpoint
	input ResumeInput
	step  int
}

// ResumeSuspended continues a suspended session from its persisted checkpoint—even from a
// brand-new Agent instance or process—after an external approval or async tool completes.
func (a *Agent) ResumeSuspended(ctx context.Context, in ResumeInput) (*RunResult, error) {
	started := time.Now()
	if in.SessionID == "" {
		return nil, ErrNoPendingAction
	}
	a.asyncCompact.cancel(in.SessionID)

	unlock, err := a.locks.acquire(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	records, err := a.sessions.Load(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	cp := activeCheckpoint(records)
	if cp == nil {
		return nil, ErrNoPendingAction
	}
	if in.Token == "" || in.Token != cp.Action.Token {
		return nil, ErrInvalidResumeToken
	}

	// Validate resume payload before mutating session state.
	switch cp.Action.Kind {
	case SuspendKindTool:
		if in.ToolResult == nil {
			return nil, errors.New("agent: Resume requires ToolResult for tool suspension")
		}
	case SuspendKindApproval:
		if in.Approved == nil && in.ToolResult == nil {
			return nil, errors.New("agent: Resume requires Approved (or ToolResult) for approval suspension")
		}
	}

	model := a.resolveModel(cp.Model)
	if in.Model != "" && in.Model != "default" {
		model = in.Model
	}
	baseReasoning := cp.Reasoning
	if baseReasoning == "" {
		baseReasoning = a.reasoning
	}
	reasoning := a.resolveReasoning(baseReasoning, in.Reasoning)
	runReminder := strings.TrimSpace(cp.Reminder)
	if extra := strings.TrimSpace(in.Reminder); extra != "" {
		if runReminder != "" {
			runReminder = runReminder + "\n\n" + extra
		} else {
			runReminder = extra
		}
	}
	respFmt := cp.ResponseFormat
	if in.ResponseFormat != nil {
		respFmt = in.ResponseFormat
	}
	meta := cloneMeta(cp.Meta)
	maps.Copy(meta, in.Meta)
	ctx, _ = withRunContext(ctx, uuid.NewString(), in.SessionID, in.Sink, a.effectiveApprover(in.Approver), meta)

	resumeStarted := started
	if cp.ElapsedMs > 0 {
		resumeStarted = started.Add(-time.Duration(cp.ElapsedMs) * time.Millisecond)
	}
	resumedStep := cp.Step
	if resumedStep <= 0 {
		resumedStep = 1
	}

	l := a.newLoop(ctx, loopConfig{
		started:        resumeStarted,
		store:          a.sessions,
		sessionID:      in.SessionID,
		model:          model,
		reasoning:      reasoning,
		runReminder:    runReminder,
		responseFormat: respFmt,
		meta:           meta,
		records:        records,
		userRecID:      cp.KeepFrom,
		currentInput:   latestUserInputBlocks(records),
		resume: &resumeSpec{
			cp:    cp,
			input: in,
			step:  resumedStep,
		},
	})
	return l.run(ctx)
}

// Resume is a compatibility alias for ResumeSuspended.
func (a *Agent) Resume(ctx context.Context, in ResumeInput) (*RunResult, error) {
	return a.ResumeSuspended(ctx, in)
}

// resumeSuspendedBatch runs inside phaseResumeTools of loop.run: resolves the
// suspended call, executes any remaining calls in the batch, persists
// RecordResume + RoleTool, and returns either a completed toolBatchOutcome or
// a re-suspended RunResult.
func (l *loop) resumeSuspendedBatch(ctx context.Context, spec *resumeSpec) (toolBatchOutcome, *RunResult, error) {
	cp := spec.cp
	in := spec.input
	resumedStep := spec.step

	_, toolMap, err := l.resolveStepTools(ctx, resumedStep)
	if err != nil {
		return toolBatchOutcome{}, nil, err
	}

	completedMap := make(map[string]ToolResult, len(cp.CompletedResults)+1+len(cp.RemainingCalls))
	completedList := append([]ToolResult(nil), cp.CompletedResults...)
	for _, r := range cp.CompletedResults {
		completedMap[r.ToolCallID] = r
	}
	batchParallel := cp.ParallelUsed

	reSuspend := func(sig *toolSuspendSignal) (toolBatchOutcome, *RunResult, error) {
		if rerr := l.appendRecord(ctx, Record{
			ID:          uuid.NewString(),
			Kind:        RecordResume,
			ResumeToken: cp.Action.Token,
			CreatedAt:   time.Now(),
		}); rerr != nil {
			return toolBatchOutcome{}, nil, rerr
		}
		allCompleted := append([]ToolResult(nil), completedList...)
		allCompleted = append(allCompleted, sig.Completed...)
		suspRes, suspErr := l.persistSuspend(ctx, cp.Action.AssistantMsgID, &toolSuspendSignal{
			Kind:          sig.Kind,
			Call:          sig.Call,
			Err:           sig.Err,
			Completed:     allCompleted,
			Remaining:     sig.Remaining,
			OriginalOrder: cp.OriginalOrder,
			ParallelUsed:  max(batchParallel, sig.ParallelUsed),
		})
		return toolBatchOutcome{}, suspRes, suspErr
	}

	// 1. Resolve the suspended call itself.
	var resolved ToolResult
	switch {
	case in.ToolResult != nil:
		resolved = *in.ToolResult
		if resolved.ToolCallID == "" {
			resolved.ToolCallID = cp.Action.ToolCall.ID
		}
		if resolved.Name == "" {
			resolved.Name = cp.Action.ToolCall.Name
		}
		if batchParallel < 1 {
			batchParallel = 1
		}
		l.agent.emit(ctx, Event{
			Type:       EventToolEnd,
			SessionID:  l.sessionID,
			Step:       resumedStep,
			ToolResult: &resolved,
		})
	case cp.Action.Kind == SuspendKindApproval && !*in.Approved:
		reason := strings.TrimSpace(in.RejectReason)
		if reason == "" {
			reason = "tool call rejected by approver"
		}
		resolved = ToolResult{
			ToolCallID: cp.Action.ToolCall.ID,
			Name:       cp.Action.ToolCall.Name,
			Content:    reason,
			IsError:    true,
		}
		l.agent.emit(ctx, Event{
			Type:       EventToolEnd,
			SessionID:  l.sessionID,
			Step:       resumedStep,
			ToolResult: &resolved,
		})
	default:
		// Approved: run the tool directly (permission already granted).
		var execErr error
		l.usageAcc.setParentUsage(l.progress.totalUsage)
		resolved, execErr = l.agent.executeToolApproved(ctx, l.sessionID, resumedStep, toolMap, cp.Action.ToolCall, l.usageAcc)
		l.progress.totalUsage.Add(l.usageAcc.drainSubUsage())
		if execErr != nil {
			var isusp *internalSuspend
			if errors.As(execErr, &isusp) {
				// Two-stage suspension: user approved the tool, and the tool itself
				// initiated an async operation and suspended for its callback.
				return reSuspend(&toolSuspendSignal{
					Kind:          isusp.Kind,
					Call:          cp.Action.ToolCall,
					Err:           isusp.Err,
					Remaining:     cp.RemainingCalls,
					OriginalOrder: cp.OriginalOrder,
					ParallelUsed:  batchParallel,
				})
			}
			return toolBatchOutcome{}, nil, execErr
		}
		if batchParallel < 1 {
			batchParallel = 1
		}
	}
	completedMap[resolved.ToolCallID] = resolved
	completedList = append(completedList, resolved)

	persistBatch := func(blocks []ContentBlock) error {
		if err := l.appendRecord(ctx, Record{
			ID:          uuid.NewString(),
			Kind:        RecordResume,
			ResumeToken: cp.Action.Token,
			CreatedAt:   time.Now(),
		}); err != nil {
			return err
		}
		toolMsg := Message{
			ID:        uuid.NewString(),
			Role:      RoleTool,
			Blocks:    blocks,
			CreatedAt: time.Now(),
		}
		return l.appendRecord(ctx, Record{
			ID:        uuid.NewString(),
			Kind:      RecordMessage,
			Message:   &toolMsg,
			CreatedAt: time.Now(),
		})
	}

	// 2. Run any remaining tool calls from the same batch.
	if len(cp.RemainingCalls) > 0 {
		l.usageAcc.setParentUsage(l.progress.totalUsage)
		remOutcome, suspSig, remErr := l.agent.dispatchTools(ctx, l.sessionID, resumedStep, toolMap, cp.RemainingCalls, l.sq, l.usageAcc)
		l.progress.totalUsage.Add(l.usageAcc.drainSubUsage())
		if suspSig != nil {
			return reSuspend(suspSig)
		}
		batchParallel = max(batchParallel, remOutcome.stats.parallelUsed)
		for _, b := range remOutcome.blocks {
			if b.ToolResult != nil {
				completedMap[b.ToolResult.ToolCallID] = *b.ToolResult
				completedList = append(completedList, *b.ToolResult)
			}
		}
		if remErr != nil {
			// Persist resolution + tool results so history stays consistent even on fatal error.
			_ = persistBatch(orderToolResultBlocks(completedMap, cp.OriginalOrder))
			return toolBatchOutcome{}, nil, remErr
		}
	}

	// 3. Persist RecordResume (prevents token replay) + the completed RoleTool message.
	resultBlocks := orderToolResultBlocks(completedMap, cp.OriginalOrder)
	if err := persistBatch(resultBlocks); err != nil {
		return toolBatchOutcome{}, nil, err
	}

	calls := toolCallsByMessageID(l.records, cp.Action.AssistantMsgID)
	return buildToolBatchOutcome(calls, resultBlocks, batchParallel), nil, nil
}

func toolCallsByMessageID(records []Record, id string) []ToolCall {
	if id != "" {
		for i := len(records) - 1; i >= 0; i-- {
			if records[i].Message != nil && records[i].Message.ID == id {
				return records[i].Message.ToolCalls()
			}
		}
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Message != nil && records[i].Message.Role == RoleAssistant {
			if calls := records[i].Message.ToolCalls(); len(calls) > 0 {
				return calls
			}
		}
	}
	return nil
}
