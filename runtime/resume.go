package runtime

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ResumeSuspended continues a suspended session from its persisted checkpoint—even from a
// brand-new Agent instance or process—after an external approval or async tool completes.
func (a *Agent) ResumeSuspended(ctx context.Context, in ResumeInput) (runRes *RunResult, runErr error) {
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

	a.emit(ctx, Event{Type: EventRunStart, SessionID: in.SessionID, Step: resumedStep, Status: "resuming", Meta: meta})
	sq := a.active.register(in.SessionID)
	defer a.active.unregister(in.SessionID, sq)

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
		sq:             sq,
	})
	l.steps = cp.Step
	l.totalUsage = cp.TotalUsage

	_, toolMap, err := l.resolveStepTools(ctx, resumedStep)
	if err != nil {
		return l.finish(ctx, StopError, err)
	}

	// Build map of already-completed tool results in this batch.
	completedMap := make(map[string]ToolResult, len(cp.CompletedResults)+1+len(cp.RemainingCalls))
	completedList := append([]ToolResult(nil), cp.CompletedResults...)
	for _, r := range cp.CompletedResults {
		completedMap[r.ToolCallID] = r
	}

	// Helper to re-suspend cleanly (closes previous token and writes a fresh checkpoint).
	reSuspend := func(sig *toolSuspendSignal) (*RunResult, error) {
		if rerr := l.appendRecord(ctx, Record{
			ID:          uuid.NewString(),
			Kind:        RecordResume,
			ResumeToken: cp.Action.Token,
			CreatedAt:   time.Now(),
		}); rerr != nil {
			return l.finish(ctx, StopError, rerr)
		}
		allCompleted := append([]ToolResult(nil), completedList...)
		allCompleted = append(allCompleted, sig.Completed...)
		return l.persistSuspend(ctx, cp.Action.AssistantMsgID, &toolSuspendSignal{
			Kind:          sig.Kind,
			Call:          sig.Call,
			Err:           sig.Err,
			Completed:     allCompleted,
			Remaining:     sig.Remaining,
			OriginalOrder: cp.OriginalOrder,
		})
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
		a.emit(ctx, Event{
			Type:       EventToolEnd,
			SessionID:  in.SessionID,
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
		a.emit(ctx, Event{
			Type:       EventToolEnd,
			SessionID:  in.SessionID,
			Step:       resumedStep,
			ToolResult: &resolved,
		})
	default:
		// Approved: run the tool directly (permission already granted).
		var execErr error
		l.usageAcc.setParentUsage(l.totalUsage)
		resolved, execErr = a.executeToolApproved(ctx, in.SessionID, resumedStep, toolMap, cp.Action.ToolCall, l.usageAcc)
		l.totalUsage.Add(l.usageAcc.drainSubUsage())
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
				})
			}
			return l.finish(ctx, StopError, execErr)
		}
	}
	completedMap[resolved.ToolCallID] = resolved
	completedList = append(completedList, resolved)

	persistBatch := func() error {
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
			Blocks:    orderToolResultBlocks(completedMap, cp.OriginalOrder),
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
		l.usageAcc.setParentUsage(l.totalUsage)
		remBlocks, suspSig, remErr := a.dispatchTools(ctx, in.SessionID, resumedStep, toolMap, cp.RemainingCalls, sq, l.usageAcc)
		l.totalUsage.Add(l.usageAcc.drainSubUsage())
		if suspSig != nil {
			return reSuspend(suspSig)
		}
		for _, b := range remBlocks {
			if b.ToolResult != nil {
				completedMap[b.ToolResult.ToolCallID] = *b.ToolResult
				completedList = append(completedList, *b.ToolResult)
			}
		}
		if remErr != nil {
			// Persist resolution + tool results so history stays consistent even on fatal error.
			_ = persistBatch()
			return l.finish(ctx, StopError, remErr)
		}
	}

	// 3. Persist RecordResume (prevents token replay) + the completed RoleTool message.
	if err := persistBatch(); err != nil {
		return l.finish(ctx, StopError, err)
	}

	// Drain any interrupt steering queued during resumed tool execution before
	// entering the next model step.
	if steered := sq.drainInterrupt(); len(steered) > 0 {
		if err := l.applySteerMessages(ctx, steered); err != nil {
			return l.finish(ctx, StopError, err)
		}
	}

	// 4. Continue the shared loop.
	res, err := l.run(ctx)
	if err == nil && res != nil && res.StopReason == StopEndTurn {
		l.maybeScheduleAsyncCompact(ctx)
	}
	return res, err
}

// Resume is a compatibility alias for ResumeSuspended.
func (a *Agent) Resume(ctx context.Context, in ResumeInput) (*RunResult, error) {
	return a.ResumeSuspended(ctx, in)
}
