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
	a.cancelAsyncCompact(in.SessionID)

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
			return nil, errors.New("agent: ResumeSuspended requires ToolResult for tool suspension")
		}
	case SuspendKindApproval:
		if in.Approved == nil && in.ToolResult == nil {
			return nil, errors.New("agent: ResumeSuspended requires Approved (or ToolResult) for approval suspension")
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

// resumeSuspendedBatch runs inside phaseResumeTools of loop.run: delegates batch
// execution to ToolDispatcher, persists RecordResume + RoleTool (or re-suspends),
// and hands the completed ToolBatchOutcome into phaseSettleTools.
func (l *loop) resumeSuspendedBatch(ctx context.Context, spec *resumeSpec) (ToolBatchOutcome, *RunResult, error) {
	cp := spec.cp
	resumedStep := spec.step

	_, toolMap, err := l.resolveStepTools(ctx, resumedStep)
	if err != nil {
		return ToolBatchOutcome{}, nil, err
	}

	assistantCalls := toolCallsByMessageID(l.records, cp.Action.AssistantMsgID)
	l.usageAcc.setParentUsage(l.progress.TotalUsage)
	outcome, suspSig, remErr := l.agent.toolDispatcher.ResumeBatch(ctx, ToolResumeRequest{
		Dispatch:       l.toolDispatchRequest(ctx, resumedStep, toolMap, cp.RemainingCalls),
		Checkpoint:     cp,
		Input:          spec.input,
		AssistantCalls: assistantCalls,
	})
	l.progress.TotalUsage.Add(l.usageAcc.drainSubUsage())

	if suspSig != nil {
		if rerr := l.appendRecord(ctx, Record{
			ID:          uuid.NewString(),
			Kind:        RecordResume,
			ResumeToken: cp.Action.Token,
			CreatedAt:   time.Now(),
		}); rerr != nil {
			return ToolBatchOutcome{}, nil, rerr
		}
		suspRes, suspErr := l.persistSuspend(ctx, cp.Action.AssistantMsgID, suspSig)
		return ToolBatchOutcome{}, suspRes, suspErr
	}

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

	if remErr != nil {
		if len(outcome.Blocks) > 0 {
			_ = persistBatch(outcome.Blocks)
		}
		return ToolBatchOutcome{}, nil, remErr
	}
	if err := persistBatch(outcome.Blocks); err != nil {
		return ToolBatchOutcome{}, nil, err
	}
	return outcome, nil, nil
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
