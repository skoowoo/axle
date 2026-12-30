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
		return nil, errors.New("axle: NoPersist requires SessionStore")
	}
	return a.run(ctx, store, in.NoPersist, in)
}

func (a *Agent) run(ctx context.Context, store SessionStore, ephemeral bool, in RunInput) (*RunResult, error) {
	started := time.Now()
	model := a.resolveModel(in.Model)
	reasoning := a.resolveReasoning(a.reasoning, in.Reasoning)
	meta := cloneMeta(in.Meta)
	ctx, rc := withRunContext(ctx, uuid.NewString(), in.SessionID, in.Sink, a.effectiveApprover(in.Approver), meta)

	var unlock func()
	if !ephemeral && in.SessionID != "" {
		a.cancelAsyncCompact(in.SessionID)
		var lerr error
		unlock, lerr = a.locks.acquire(ctx, in.SessionID)
		if lerr != nil {
			return nil, lerr
		}
		defer unlock()
	}

	sessionID, err := store.OpenOrCreate(ctx, in.SessionID, a.sessionOpenMeta(model, meta))
	if err != nil {
		return nil, err
	}
	rc.sessionID = sessionID
	if !ephemeral && unlock == nil {
		a.cancelAsyncCompact(sessionID)
		var lerr error
		unlock, lerr = a.locks.acquire(ctx, sessionID)
		if lerr != nil {
			return nil, lerr
		}
		defer unlock()
	}

	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if activeCheckpoint(records) != nil {
		return nil, ErrSessionSuspended
	}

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
	agent          *Agent
	store          SessionStore
	ephemeral      bool
	sessionID      string
	started        time.Time
	model          string
	reasoning      ReasoningEffort
	runReminder    string
	responseFormat *ResponseFormat
	meta           map[string]any
	records        []Record
	userRecID      string
	currentInput   []ContentBlock
	resume         *resumeSpec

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
		agent:          a,
		store:          cfg.store,
		ephemeral:      cfg.ephemeral,
		sessionID:      cfg.sessionID,
		started:        cfg.started,
		model:          cfg.model,
		reasoning:      cfg.reasoning,
		runReminder:    cfg.runReminder,
		responseFormat: cfg.responseFormat,
		meta:           cfg.meta,
		records:        cfg.records,
		userRecID:      cfg.userRecID,
		currentInput:   cfg.currentInput,
		resume:         cfg.resume,
		policies:       a.loopPolicies,
		subScope:       subAgentScopeFromContext(ctx),
		usageAcc:       newUsageAccumulator(a.budgets.MaxTotalTokens),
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
		l.restoreCheckpointProgress(l.resume.cp)
		l.agent.emit(ctx, Event{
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
		l.agent.emit(ctx, Event{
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
				l.agent.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.progress.Steps, Status: "thinking"})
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
				l.agent.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.progress.Steps, Status: "thinking"})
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
			l.agent.emit(ctx, Event{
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

			toolMsg := Message{
				ID:        uuid.NewString(),
				Role:      RoleTool,
				Blocks:    batch.Blocks,
				CreatedAt: time.Now(),
			}
			if err := l.appendRecord(ctx, Record{
				ID:        uuid.NewString(),
				Kind:      RecordMessage,
				Message:   &toolMsg,
				CreatedAt: time.Now(),
			}); err != nil {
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
