package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// loopPhase enumerates the explicit states of Axle's core agent state machine.
type loopPhase int

const (
	phaseResumeTools loopPhase = iota // ResumeSuspended entry: finish suspended tool batch
	phasePlan                         // BeforeStep policies (stop guards, wrap-up, notices, adaptive compute)
	phaseCallModel                    // ToolSources -> PromptComposer + Reminders -> SessionEngine -> LLMProvider
	phaseRunTools                     // ToolDispatcher execution (parallel/barrier waves, permissions, Suspend)
	phaseSettleTools                  // Batch stats, SteerInterrupt preemption, AfterToolBatch policies
	phaseCheckFinish                  // Clear lastBatch, OnFinishCandidate gates, atomic SteerFollowUp
	phaseFinish                       // Terminal exit -> After-loop teardown
)

// Run executes the core agent loop:
// Session lock & load -> Before-loop setup -> State machine loop -> After-loop teardown.
func (a *Agent) Run(ctx context.Context, in RunInput) (*RunResult, error) {
	store := a.sessions
	if in.SessionStore != nil {
		store = in.SessionStore
	} else if in.NoPersist {
		store = NewEphemeralStore()
	}
	return a.run(ctx, store, in.NoPersist, in)
}

func (a *Agent) run(ctx context.Context, store SessionStore, ephemeral bool, in RunInput) (*RunResult, error) {
	started := time.Now()
	model := a.resolveModel(in.Model)
	reasoning := a.resolveReasoning(a.reasoning, in.Reasoning)
	meta := cloneMeta(in.Meta)
	ctx, rc := withRunContext(ctx, uuid.NewString(), in.SessionID, in.Sink, a.effectiveApprover(in.Approver), meta)

	sessionID, records, cp, release, err := a.admitSession(ctx, store, in.SessionID, a.sessionOpenMeta(model, meta), ephemeral)
	if err != nil {
		return nil, err
	}
	defer release()
	if cp != nil {
		return nil, ErrSessionSuspended
	}
	rc.sessionID = sessionID

	l := a.newLoop(ctx, loopConfig{
		started:        started,
		store:          store,
		ephemeral:      ephemeral,
		sessionID:      sessionID,
		model:          model,
		reasoning:      reasoning,
		runReminder:    in.Reminder,
		responseFormat: in.ResponseFormat,
		meta:           meta,
		records:        records,
		currentInput:   in.Blocks,
	})
	return l.run(ctx)
}

type loopConfig struct {
	started        time.Time
	store          SessionStore
	ephemeral      bool
	sessionID      string
	model          string
	reasoning      ReasoningEffort
	runReminder    string // RunInput.Reminder (enriched with RunReminders in Before-Loop) or checkpoint reminder
	responseFormat *ResponseFormat
	meta           map[string]any
	records        []Record
	userRecID      string
	currentInput   []ContentBlock
	resume         *resumeSpec
}

// loop represents one concrete execution of Agent.Run or Agent.ResumeSuspended,
// holding all mutable per-run state while keeping Agent stateless across sessions.
type loop struct {
	loopConfig
	agent *Agent

	progress      LoopProgress
	lastUsage     Usage
	lastAssistant Message
	lastSysPrompt SystemPrompt
	lastTools     []ToolSpec

	policies []LoopPolicy
	sq       *steerQueue
	subScope *subAgentScope
	usageAcc *usageAccumulator
}

func (a *Agent) newLoop(ctx context.Context, cfg loopConfig) *loop {
	return &loop{
		loopConfig: cfg,
		agent:      a,
		policies:   a.loopPolicies,
		subScope:   subAgentScopeFromContext(ctx),
		usageAcc:   newUsageAccumulator(a.budgets.MaxTotalTokens),
	}
}

// run is the core runtime state machine shared by Agent.Run and Agent.ResumeSuspended:
//
//  1. Before Loop  — pre-compact, collect RunReminders, persist user input (or restore checkpoint),
//     emit EventRunStart, and register the mid-run steer queue.
//  2. State Loop   — explicit state transitions across:
//     phaseResumeTools -> phasePlan -> phaseCallModel -> phaseRunTools / phaseCheckFinish -> phaseSettleTools
//  3. After Loop   — emit EventError/EventRunEnd, build RunResult, and schedule async pre-compaction.
func (l *loop) run(ctx context.Context) (*RunResult, error) {
	// ═══ 1. Before Loop: initialize run / resume lifecycle ═══════════════════
	phase := phasePlan
	if l.resume != nil {
		l.progress = l.resume.cp.progress()
		l.emit(ctx, Event{
			Type:      EventRunStart,
			SessionID: l.sessionID,
			Step:      l.resume.step,
			Status:    "resuming",
			Meta:      l.meta,
		})
		phase = phaseResumeTools
	} else {
		// Compact prior history before collecting run reminders and appending the new
		// user message so reminders (such as lexical recall cues) see the post-compact state.
		if err := l.prepareNewRun(ctx); err != nil {
			return nil, err
		}
		l.emit(ctx, Event{
			Type:      EventRunStart,
			SessionID: l.sessionID,
			Status:    "working",
			Meta:      l.meta,
		})
	}
	if !l.ephemeral {
		l.sq = l.agent.active.register(l.sessionID)
		defer l.agent.active.unregister(l.sessionID, l.sq)
	}

	// ═══ 2. Core State Machine Loop ══════════════════════════════════════════
	var (
		plan         StepPlan
		stepTools    map[string]Tool
		stepCalls    []ToolCall
		stepMsgID    string
		settledBatch ToolBatchOutcome
		stopReason   = StopEndTurn
		fatalErr     error
	)

	for phase != phaseFinish {
		switch phase {

		// [Resume Entry] Resolve suspended call + remaining batch via ToolDispatcher.
		case phaseResumeTools:
			batch, suspRes, err := l.resumeSuspendedBatch(ctx, l.resume)
			if suspRes != nil {
				return suspRes, err
			}
			if err != nil {
				fatalErr = err
				phase = phaseFinish
				continue
			}
			settledBatch = batch
			phase = phaseSettleTools

		// [Step Plan & Policy Hook] Cancellation, live token budget, and BeforeStep policies.
		case phasePlan:
			if err := ctx.Err(); err != nil {
				fatalErr = err
				phase = phaseFinish
				continue
			}
			if l.subScope.isBudgetExceeded() {
				stopReason = StopTokenBudget
				phase = phaseFinish
				continue
			}
			plan = NormalStepPlan(l.model, l.reasoning)

			// Extension point (BeforeStep): stop guards, wrap-up conversion, built-in notices, adaptive compute.
			if reason, stop := l.runBeforeStepPolicies(ctx, &plan); stop {
				stopReason = reason
				phase = phaseFinish
				continue
			}
			if plan.TerminalStop != "" && plan.Mode != StepModeWrapUp {
				stopReason = plan.TerminalStop
				phase = phaseFinish
				continue
			}
			phase = phaseCallModel

		// [Model Step] ToolSources -> PromptComposer + Reminders -> SessionEngine -> LLMProvider.
		case phaseCallModel:
			if plan.TerminalStop != "" {
				stopReason = plan.TerminalStop
			}
			nextStep := l.progress.Steps + 1
			if !plan.BestEffort {
				l.progress.Steps = nextStep
				l.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.progress.Steps, Status: "thinking"})
			}

			var (
				specs   []ToolSpec
				toolMap map[string]Tool
				err     error
			)
			if !plan.DisableTools {
				specs, toolMap, err = l.resolveStepTools(ctx, nextStep)
				if err != nil {
					if !plan.BestEffort || errors.Is(err, context.Canceled) {
						fatalErr = err
					}
					phase = phaseFinish
					continue
				}
			}

			sysPrompt, msgs, reminder, err := l.assembleStepContext(ctx, nextStep, &specs, &toolMap, plan)
			if err != nil {
				if !plan.BestEffort || errors.Is(err, context.Canceled) {
					fatalErr = err
				}
				phase = phaseFinish
				continue
			}
			if plan.BestEffort {
				l.progress.Steps = nextStep
				l.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.progress.Steps, Status: "thinking"})
			}
			if !plan.DisableTools {
				l.lastSysPrompt = sysPrompt
				l.lastTools = specs
			}

			req := ModelRequest{
				SessionID:      l.sessionID,
				Model:          plan.Model,
				System:         sysPrompt,
				Messages:       msgs,
				Tools:          specs,
				Reasoning:      plan.Reasoning,
				MaxTokens:      l.agent.maxTokens,
				ResponseFormat: l.responseFormat,
				Meta:           l.meta,
			}
			var specsPtr *[]ToolSpec
			var toolMapPtr *map[string]Tool
			if !plan.DisableTools {
				specsPtr = &specs
				toolMapPtr = &toolMap
			}

			stepStarted := time.Now()
			outcome, err := l.callModelWithOverflowFallback(ctx, stepStarted, req, reminder, specsPtr, toolMapPtr)
			if err != nil {
				if !plan.BestEffort || errors.Is(err, context.Canceled) {
					fatalErr = err
				}
				phase = phaseFinish
				continue
			}

			l.lastUsage = outcome.Usage
			l.recordUsage(outcome.Usage)
			l.lastAssistant = outcome.Message
			if plan.TerminalStop != "" {
				stopReason = plan.TerminalStop
			} else if outcome.StopReason != "" {
				stopReason = outcome.StopReason
			} else {
				stopReason = StopEndTurn
			}

			if err := l.appendRecord(ctx, Record{
				ID:        uuid.NewString(),
				Kind:      RecordMessage,
				Message:   &outcome.Message,
				CreatedAt: time.Now(),
			}); err != nil {
				if !plan.BestEffort || errors.Is(err, context.Canceled) {
					fatalErr = err
				}
				phase = phaseFinish
				continue
			}
			l.emit(ctx, Event{
				Type:       EventStepEnd,
				SessionID:  l.sessionID,
				Step:       l.progress.Steps,
				Message:    &outcome.Message,
				Usage:      &outcome.Usage,
				DurationMs: time.Since(stepStarted).Milliseconds(),
				TTFTMs:     outcome.TTFTMs,
			})

			if plan.TerminalStop != "" {
				phase = phaseFinish
				continue
			}
			if calls := outcome.Message.ToolCalls(); len(calls) > 0 {
				stepTools = toolMap
				stepCalls = calls
				stepMsgID = outcome.Message.ID
				phase = phaseRunTools
			} else {
				phase = phaseCheckFinish
			}

		// [Tool Dispatch] Delegate wave execution, permissions/approvals, and Suspend to ToolDispatcher.
		case phaseRunTools:
			l.usageAcc.setParentUsage(l.progress.TotalUsage)
			batch, suspSig, dispatchErr := l.agent.toolDispatcher.ExecuteBatch(ctx, l.toolDispatchRequest(ctx, l.progress.Steps, stepTools, stepCalls))
			l.progress.TotalUsage.Add(l.usageAcc.drainSubUsage())
			if suspSig != nil {
				return l.persistSuspend(ctx, stepMsgID, suspSig)
			}

			if err := l.appendRecord(ctx, newToolResultRecord(batch.Blocks)); err != nil {
				fatalErr = err
				phase = phaseFinish
				continue
			}
			if dispatchErr != nil {
				fatalErr = dispatchErr
				phase = phaseFinish
				continue
			}
			settledBatch = batch
			phase = phaseSettleTools

		// [Post-Tool Settlement — shared by Run & Resume] Stats, SteerInterrupt, AfterToolBatch policies.
		case phaseSettleTools:
			l.progress.LastBatch = settledBatch.Stats

			if steered := l.sq.drainInterrupt(); len(steered) > 0 {
				if err := l.applySteerMessages(ctx, steered); err != nil {
					fatalErr = err
					phase = phaseFinish
					continue
				}
				phase = phasePlan
				continue
			}

			// Extension point (AfterToolBatch): repeat-fail guard, future semantic stall detection.
			if reason, stop := l.runAfterToolBatchPolicies(ctx, settledBatch); stop {
				stopReason = reason
				phase = phaseFinish
				continue
			}
			phase = phasePlan

		// [Finish Gate] Clear lastBatch, OnFinishCandidate policies, and atomic SteerFollowUp check.
		case phaseCheckFinish:
			l.progress.ClearLastBatch()

			// Extension point (OnFinishCandidate): future CompletionVerifier / Critic gates.
			cont, err := l.runFinishCandidatePolicies(ctx)
			if err != nil {
				fatalErr = err
				phase = phaseFinish
				continue
			}
			if cont {
				phase = phasePlan
				continue
			}

			if steered := l.sq.drainOrClose(); len(steered) > 0 {
				if err := l.applySteerMessages(ctx, steered); err != nil {
					fatalErr = err
					phase = phaseFinish
					continue
				}
				phase = phasePlan
				continue
			}
			phase = phaseFinish
		}
	}

	// ═══ 3. After Loop: terminal events, RunResult & async pre-compaction ════
	res, err := l.finish(ctx, stopReason, fatalErr)
	if !l.ephemeral && err == nil && res != nil && res.StopReason == StopEndTurn {
		l.maybeScheduleAsyncCompact(ctx)
	}
	return res, err
}

// resumeSpec carries the checkpoint being resumed into loop.run's phaseResumeTools.
type resumeSpec struct {
	cp    *SuspendCheckpoint
	input ResumeInput
	step  int
}

// newCheckpoint captures the loop's current execution state for a suspended batch.
func (l *loop) newCheckpoint(assistantMsgID string, sig *ToolSuspendSignal) SuspendCheckpoint {
	return SuspendCheckpoint{
		Action: PendingAction{
			Token:          uuid.NewString(),
			Kind:           sig.Kind,
			ToolCall:       sig.Call,
			Reason:         sig.Err.Reason,
			Payload:        sig.Err.Payload,
			AssistantMsgID: assistantMsgID,
			CreatedAt:      time.Now(),
		},
		CompletedResults:      sig.Completed,
		RemainingCalls:        sig.Remaining,
		OriginalOrder:         sig.OriginalOrder,
		Model:                 l.model,
		Reasoning:             l.reasoning,
		Reminder:              l.runReminder,
		ResponseFormat:        l.responseFormat,
		KeepFrom:              l.userRecID,
		Meta:                  l.meta,
		Step:                  l.progress.Steps,
		TotalUsage:            l.progress.TotalUsage,
		ElapsedMs:             time.Since(l.started).Milliseconds(),
		ConsecutiveToolErrors: l.progress.ConsecutiveToolErrors,
		RepeatFailCount:       l.progress.RepeatFailCount,
		LastFailSig:           l.progress.LastFailSig,
		ParallelUsed:          sig.ParallelUsed,
	}
}

// persistSuspend appends a RecordSuspend checkpoint, emits EventSuspended and
// EventRunEnd, and returns a StopSuspended RunResult.
func (l *loop) persistSuspend(ctx context.Context, assistantMsgID string, sig *ToolSuspendSignal) (*RunResult, error) {
	cp := l.newCheckpoint(assistantMsgID, sig)
	action := cp.Action
	if err := l.appendRecord(ctx, Record{
		ID:        uuid.NewString(),
		Kind:      RecordSuspend,
		Suspend:   &cp,
		CreatedAt: time.Now(),
	}); err != nil {
		return l.finish(ctx, StopError, err)
	}
	l.emit(ctx, Event{
		Type:          EventSuspended,
		SessionID:     l.sessionID,
		Step:          l.progress.Steps,
		PendingAction: &action,
		StopReason:    StopSuspended,
	})
	l.emit(ctx, Event{
		Type:       EventRunEnd,
		SessionID:  l.sessionID,
		Step:       l.progress.Steps,
		Usage:      &l.progress.TotalUsage,
		StopReason: StopSuspended,
		DurationMs: time.Since(l.started).Milliseconds(),
	})
	return &RunResult{
		RunID:           runIDFromContext(ctx),
		SessionID:       l.sessionID,
		Message:         l.lastAssistant,
		Steps:           l.progress.Steps,
		TotalUsage:      l.progress.TotalUsage,
		LastInputTokens: l.lastUsage.PromptTokens(),
		ContextWindow:   l.agent.ContextWindow(),
		StopReason:      StopSuspended,
		PendingAction:   &action,
		Duration:        time.Since(l.started),
	}, nil
}

// resumeSuspendedBatch runs inside phaseResumeTools of loop.run: delegates batch
// execution to ToolDispatcher, persists RecordResume + RoleTool (or re-suspends),
// and hands the completed ToolBatchOutcome into phaseSettleTools.
func (l *loop) resumeSuspendedBatch(ctx context.Context, spec *resumeSpec) (ToolBatchOutcome, *RunResult, error) {
	cp := spec.cp
	_, toolMap, err := l.resolveStepTools(ctx, spec.step)
	if err != nil {
		return ToolBatchOutcome{}, nil, err
	}

	l.usageAcc.setParentUsage(l.progress.TotalUsage)
	outcome, suspSig, remErr := l.agent.toolDispatcher.ResumeBatch(ctx, ToolResumeRequest{
		Dispatch:       l.toolDispatchRequest(ctx, spec.step, toolMap, cp.RemainingCalls),
		Checkpoint:     cp,
		Input:          spec.input,
		AssistantCalls: toolCallsByMessageID(l.records, cp.Action.AssistantMsgID),
	})
	l.progress.TotalUsage.Add(l.usageAcc.drainSubUsage())

	resolve := func(blocks []ContentBlock, withToolResults bool) error {
		if err := l.appendRecord(ctx, newResumeRecord(cp.Action.Token, nil)); err != nil {
			return err
		}
		if !withToolResults {
			return nil
		}
		return l.appendRecord(ctx, newToolResultRecord(blocks))
	}

	if suspSig != nil {
		if err := resolve(nil, false); err != nil {
			return ToolBatchOutcome{}, nil, err
		}
		suspRes, suspErr := l.persistSuspend(ctx, cp.Action.AssistantMsgID, suspSig)
		return ToolBatchOutcome{}, suspRes, suspErr
	}
	if remErr != nil {
		// Keep the checkpoint unresolved unless partial results were produced.
		if len(outcome.Blocks) > 0 {
			_ = resolve(outcome.Blocks, true)
		}
		return ToolBatchOutcome{}, nil, remErr
	}
	if err := resolve(outcome.Blocks, true); err != nil {
		return ToolBatchOutcome{}, nil, err
	}
	return outcome, nil, nil
}
