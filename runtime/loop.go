package runtime

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
)

// loopPhase enumerates the explicit states of Axle's core agent state machine.
type loopPhase int

const (
	phaseResumeTools loopPhase = iota // ResumeSuspended entry: finish suspended tool batch
	phasePlan                         // Stop guards, WrapUp transition, and BeforeStep policies
	phaseCallModel                    // Tool resolution, prompt/reminder assembly, compaction, model stream
	phaseRunTools                     // Parallel/barrier tool dispatch, permissions, approvals, Suspend
	phaseSettleTools                  // Batch stats, SteerInterrupt preemption, AfterToolBatch policies
	phaseCheckFinish                  // Clear lastBatch, OnFinishCandidate gates, SteerFollowUp
	phaseFinish                       // Terminal exit -> After-loop teardown
)

// Run executes the core agent loop:
// Session lock & load -> Before-loop setup -> State machine loop -> After-loop teardown.
func (a *Agent) Run(ctx context.Context, in RunInput) (*RunResult, error) {
	store := a.sessions
	if in.NoPersist {
		store = NewEphemeralSessionStore()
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
		a.asyncCompact.cancel(in.SessionID)
		var lerr error
		unlock, lerr = a.locks.acquire(ctx, in.SessionID)
		if lerr != nil {
			return nil, lerr
		}
		defer unlock()
	}

	sessionID, err := store.OpenOrCreate(ctx, in.SessionID, SessionMeta{
		Cwd:   a.cwd,
		Model: model,
		Meta:  meta,
	})
	if err != nil {
		return nil, err
	}
	rc.sessionID = sessionID
	if !ephemeral && unlock == nil {
		a.asyncCompact.cancel(sessionID)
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
	projectCtx     string
	runSkills      []SkillMeta
	meta           map[string]any
	records        []Record
	userRecID      string
	currentInput   []ContentBlock
	resume         *resumeSpec

	progress      loopProgress
	lastUsage     Usage
	lastAssistant Message
	lastSysPrompt SystemPrompt
	lastTools     []ToolSpec

	policies []loopPolicy
	sq       *steerQueue
	subScope *subAgentScope
	usageAcc *usageAccumulator
}

func (a *Agent) newLoop(ctx context.Context, cfg loopConfig) *loop {
	// Snapshot skills and project context once per Run to avoid repeated disk IO
	// and keep StaticPrefix stable across steps for prompt caching.
	runSkills := a.Skills(ctx)
	var projectCtx string
	if a.projectContext != nil {
		projectCtx = a.projectContext.Load(ctx, a.cwd)
	}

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
		projectCtx:     projectCtx,
		runSkills:      runSkills,
		meta:           cfg.meta,
		records:        cfg.records,
		userRecID:      cfg.userRecID,
		currentInput:   cfg.currentInput,
		resume:         cfg.resume,
		policies:       defaultLoopPolicies,
		subScope:       subAgentScopeFromContext(ctx),
		usageAcc:       newUsageAccumulator(a.budgets.maxTotalTokens),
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
		plan         stepPlan
		stepTools    map[string]Tool
		stepCalls    []ToolCall
		stepMsgID    string
		settledBatch toolBatchOutcome
		stopReason   = StopEndTurn
		fatalErr     error
	)

	for phase != phaseFinish {
		switch phase {

		// [Resume Entry] Resolve suspended call + remaining batch, persist RecordResume & RoleTool.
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

		// [Step Plan & Policy Hook] Stop guards, sub-agent wrap-up switch, and BeforeStep policies.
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
			if stop, reason := l.agent.stopCondition.ShouldStop(ctx, l.stopState()); stop {
				if l.shouldSynthesizeSubAgentFinal(ctx, reason) {
					plan = wrapUpStepPlan(l.model, l.reasoning, reason)
				} else {
					stopReason = reason
					phase = phaseFinish
					continue
				}
			} else {
				plan = normalStepPlan(l.model, l.reasoning)
			}

			// Extension point (BeforeStep): built-in notices, adaptive compute, soft interventions.
			if reason, stop := l.runBeforeStepPolicies(ctx, &plan); stop {
				stopReason = reason
				phase = phaseFinish
				continue
			}
			phase = phaseCallModel

		// [Model Step] ToolSources -> PromptComposer + Reminders -> Compactor -> HistoryView -> LLMProvider.
		case phaseCallModel:
			if plan.terminalStop != "" {
				stopReason = plan.terminalStop
			}
			nextStep := l.progress.steps + 1
			if !plan.bestEffort {
				l.progress.steps = nextStep
				l.agent.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.progress.steps, Status: "thinking"})
			}

			var (
				specs   []ToolSpec
				toolMap map[string]Tool
				err     error
			)
			if !plan.disableTools {
				specs, toolMap, err = l.resolveStepTools(ctx, nextStep)
				if err != nil {
					if !plan.bestEffort || errors.Is(err, context.Canceled) {
						fatalErr = err
					}
					phase = phaseFinish
					continue
				}
			}

			sysPrompt, msgs, reminder, err := l.assembleStepContext(ctx, nextStep, &specs, &toolMap, plan)
			if err != nil {
				if !plan.bestEffort || errors.Is(err, context.Canceled) {
					fatalErr = err
				}
				phase = phaseFinish
				continue
			}
			if plan.bestEffort {
				l.progress.steps = nextStep
				l.agent.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.progress.steps, Status: "thinking"})
			}
			if !plan.disableTools {
				l.lastSysPrompt = sysPrompt
				l.lastTools = specs
			}

			req := ModelRequest{
				SessionID:      l.sessionID,
				Model:          plan.model,
				System:         sysPrompt,
				Messages:       msgs,
				Tools:          specs,
				Reasoning:      plan.reasoning,
				MaxTokens:      l.agent.maxTokens,
				ResponseFormat: l.responseFormat,
				Meta:           l.meta,
			}
			var specsPtr *[]ToolSpec
			var toolMapPtr *map[string]Tool
			if !plan.disableTools {
				specsPtr = &specs
				toolMapPtr = &toolMap
			}

			stepStarted := time.Now()
			outcome, err := l.callModelWithOverflowFallback(ctx, stepStarted, req, reminder, specsPtr, toolMapPtr)
			if err != nil {
				if !plan.bestEffort || errors.Is(err, context.Canceled) {
					fatalErr = err
				}
				phase = phaseFinish
				continue
			}

			l.lastUsage = outcome.Usage
			l.recordUsage(outcome.Usage)
			l.lastAssistant = outcome.Message
			if plan.terminalStop != "" {
				stopReason = plan.terminalStop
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
				if !plan.bestEffort || errors.Is(err, context.Canceled) {
					fatalErr = err
				}
				phase = phaseFinish
				continue
			}
			l.agent.emit(ctx, Event{
				Type:       EventStepEnd,
				SessionID:  l.sessionID,
				Step:       l.progress.steps,
				Message:    &outcome.Message,
				Usage:      &outcome.Usage,
				DurationMs: time.Since(stepStarted).Milliseconds(),
				TTFTMs:     outcome.TTFTMs,
			})

			if plan.terminalStop != "" {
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

		// [Tool Dispatch] Parallel read-only waves, exclusive barriers, permissions/approvals, Suspend.
		case phaseRunTools:
			l.usageAcc.setParentUsage(l.progress.totalUsage)
			batch, suspSig, dispatchErr := l.agent.dispatchTools(ctx, l.sessionID, l.progress.steps, stepTools, stepCalls, l.sq, l.usageAcc)
			l.progress.totalUsage.Add(l.usageAcc.drainSubUsage())
			if suspSig != nil {
				return l.persistSuspend(ctx, stepMsgID, suspSig)
			}

			toolMsg := Message{
				ID:        uuid.NewString(),
				Role:      RoleTool,
				Blocks:    batch.blocks,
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
			l.progress.lastBatch = settledBatch.stats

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
			l.progress.clearLastBatch()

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

func (l *loop) prepareNewRun(ctx context.Context) error {
	prePrompt, err := l.composeSystemPrompt(ctx, nil)
	if err != nil {
		return err
	}
	if err := l.maybeCompact(ctx, l.model, prePrompt, nil, ""); err != nil {
		return err
	}
	runReminder, err := l.agent.collectRunReminder(ctx, l.sessionID, l.runReminder, l.currentInput, l.records, l.meta)
	if err != nil {
		return err
	}
	l.runReminder = runReminder

	userMsg := Message{
		ID:        uuid.NewString(),
		Role:      RoleUser,
		Blocks:    l.currentInput,
		CreatedAt: time.Now(),
		Meta:      l.meta,
	}
	userRecID := uuid.NewString()
	if err := l.appendRecord(ctx, Record{
		ID:        userRecID,
		Kind:      RecordMessage,
		Message:   &userMsg,
		CreatedAt: time.Now(),
	}); err != nil {
		return err
	}
	l.userRecID = userRecID
	return nil
}

func (l *loop) restoreCheckpointProgress(cp *SuspendCheckpoint) {
	l.progress = loopProgress{
		steps:                 cp.Step,
		totalUsage:            cp.TotalUsage,
		consecutiveToolErrors: cp.ConsecutiveToolErrors,
		repeatFailCount:       cp.RepeatFailCount,
		lastFailSig:           cp.LastFailSig,
	}
}

func (l *loop) runBeforeStepPolicies(ctx context.Context, plan *stepPlan) (StopReason, bool) {
	for _, p := range l.policies {
		if p.beforeStep == nil {
			continue
		}
		if reason, stop := p.beforeStep(ctx, l, plan); stop {
			return reason, true
		}
	}
	return "", false
}

func (l *loop) runAfterToolBatchPolicies(ctx context.Context, batch toolBatchOutcome) (StopReason, bool) {
	for _, p := range l.policies {
		if p.afterToolBatch == nil {
			continue
		}
		if reason, stop := p.afterToolBatch(ctx, l, batch); stop {
			return reason, true
		}
	}
	return "", false
}

func (l *loop) runFinishCandidatePolicies(ctx context.Context) (bool, error) {
	for _, p := range l.policies {
		if p.onFinishCandidate == nil {
			continue
		}
		cont, err := p.onFinishCandidate(ctx, l)
		if err != nil || cont {
			return cont, err
		}
	}
	return false, nil
}

func (l *loop) assembleStepContext(
	ctx context.Context,
	step int,
	specs *[]ToolSpec,
	toolMap *map[string]Tool,
	plan stepPlan,
) (SystemPrompt, []Message, string, error) {
	prevLen := len(l.records)
	sysPrompt, err := l.composeSystemPrompt(ctx, *specs)
	if err != nil {
		return SystemPrompt{}, nil, "", err
	}

	reminder, err := l.buildStepReminder(ctx, step, plan)
	if err != nil {
		return SystemPrompt{}, nil, "", err
	}

	if !plan.skipCompact {
		if err := l.maybeCompact(ctx, plan.model, sysPrompt, *specs, l.userRecID); err != nil {
			return SystemPrompt{}, nil, "", err
		}
	}
	if !plan.disableTools && len(l.records) > prevLen {
		// In-step compaction may unlock dynamic tools (such as recall_history);
		// refresh tools and system prompt before calling the model on this step.
		newSpecs, newToolMap, rerr := l.resolveStepTools(ctx, step)
		if rerr != nil {
			return SystemPrompt{}, nil, "", rerr
		}
		if !sameToolSpecNames(*specs, newSpecs) {
			*specs, *toolMap = newSpecs, newToolMap
			sysPrompt, err = l.composeSystemPrompt(ctx, *specs)
			if err != nil {
				return SystemPrompt{}, nil, "", err
			}
		}
	}

	msgs, err := l.agent.historyView.Messages(ctx, l.records)
	if err != nil {
		return SystemPrompt{}, nil, "", err
	}
	msgs = appendEphemeralReminder(msgs, reminder)
	return sysPrompt, msgs, reminder, nil
}

func (a *Agent) resolveModel(override string) string {
	if override != "" && override != "default" {
		return override
	}
	return a.model
}

func (a *Agent) resolveReasoning(base, override ReasoningEffort) ReasoningEffort {
	r := NormalizeReasoningEffort(base)
	if parsed, ok := ParseReasoningEffort(string(override)); ok {
		return parsed
	}
	return r
}

func (a *Agent) collectRunReminder(
	ctx context.Context,
	sessionID string,
	inline string,
	input []ContentBlock,
	records []Record,
	meta map[string]any,
) (string, error) {
	runReminder := strings.TrimSpace(inline)
	if len(a.runReminders) == 0 {
		return runReminder, nil
	}
	var parts []string
	if runReminder != "" {
		parts = append(parts, runReminder)
	}
	rState := ReminderState{
		SessionID: sessionID,
		Cwd:       a.cwd,
		Input:     input,
		Records:   records,
		Meta:      meta,
	}
	for _, rr := range a.runReminders {
		chunk, err := rr.Remind(ctx, rState)
		if err != nil {
			return "", err
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func (l *loop) resolveStepTools(ctx context.Context, step int) ([]ToolSpec, map[string]Tool, error) {
	tools, err := l.agent.resolveTools(ctx, step, l.sessionID, l.store, l.meta)
	if err != nil {
		return nil, nil, err
	}
	specs := make([]ToolSpec, 0, len(tools))
	toolMap := make(map[string]Tool, len(tools))
	for _, t := range tools {
		sp := t.Spec()
		specs = append(specs, sp)
		toolMap[sp.Name] = t
	}
	return specs, toolMap, nil
}

func sameToolSpecNames(a, b []ToolSpec) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name {
			return false
		}
	}
	return true
}

func (l *loop) composeSystemPrompt(ctx context.Context, tools []ToolSpec) (SystemPrompt, error) {
	return l.agent.promptComposer.Compose(ctx, PromptState{
		Cwd:                l.agent.cwd,
		ExtraWritableDirs:  l.agent.extraWritableDirs,
		Instructions:       l.agent.instructions,
		ProjectContext:     l.projectCtx,
		Skills:             l.runSkills,
		Tools:              tools,
		MaxToolConcurrency: l.agent.budgets.maxToolConcurrency,
		Meta:               l.meta,
	})
}

func (l *loop) buildStepReminder(ctx context.Context, step int, plan stepPlan) (string, error) {
	var parts []string
	if trimmed := strings.TrimSpace(l.runReminder); trimmed != "" {
		parts = append(parts, trimmed)
	}
	if !plan.skipHostStepReminders && len(l.agent.stepReminders) > 0 {
		sState := ReminderState{
			SessionID: l.sessionID,
			Step:      step,
			Cwd:       l.agent.cwd,
			Input:     l.currentInput,
			Records:   l.records,
			Meta:      l.meta,
		}
		for _, sr := range l.agent.stepReminders {
			chunk, err := sr.Remind(ctx, sState)
			if err != nil {
				return "", err
			}
			if trimmed := strings.TrimSpace(chunk); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	parts = append(parts, plan.reminders...)
	return wrapSystemReminder(parts), nil
}

func (l *loop) callModelWithOverflowFallback(
	ctx context.Context,
	stepStarted time.Time,
	req ModelRequest,
	reminder string,
	specs *[]ToolSpec,
	toolMap *map[string]Tool,
) (modelCallOutcome, error) {
	outcome, err := l.agent.callModel(ctx, l.sessionID, l.progress.steps, stepStarted, req)
	if err == nil || !isContextOverflow(err) || len(l.records) == 0 {
		return outcome, err
	}

	// Reactive compaction fallback when the provider rejects the prompt as too long.
	prevLen := len(l.records)
	if cerr := l.forceCompact(ctx, req.Model, req.System, req.Tools, "context_overflow"); cerr != nil || len(l.records) <= prevLen {
		return outcome, err
	}
	if specs != nil {
		if newSpecs, newToolMap, rerr := l.resolveStepTools(ctx, l.progress.steps); rerr == nil && !sameToolSpecNames(req.Tools, newSpecs) {
			if newSys, serr := l.composeSystemPrompt(ctx, newSpecs); serr == nil {
				req.Tools = newSpecs
				req.System = newSys
				l.lastTools = newSpecs
				l.lastSysPrompt = newSys
				*specs = newSpecs
				if toolMap != nil {
					*toolMap = newToolMap
				}
			}
		}
	}
	newMsgs, perr := l.agent.historyView.Messages(ctx, l.records)
	if perr != nil {
		return outcome, err
	}
	req.Messages = appendEphemeralReminder(newMsgs, reminder)
	return l.agent.callModel(ctx, l.sessionID, l.progress.steps, time.Now(), req)
}

func (l *loop) applySteerMessages(ctx context.Context, steered []steerMessage) error {
	for _, sm := range steered {
		msg := Message{
			ID:        uuid.NewString(),
			Role:      RoleUser,
			Blocks:    sm.Blocks,
			CreatedAt: time.Now(),
		}
		recID := uuid.NewString()
		if err := l.appendRecord(ctx, Record{
			ID:        recID,
			Kind:      RecordMessage,
			Message:   &msg,
			SteerMode: sm.Mode,
			CreatedAt: time.Now(),
		}); err != nil {
			return err
		}
		l.agent.emit(ctx, Event{
			Type:      EventSteer,
			SessionID: l.sessionID,
			Step:      l.progress.steps,
			Status:    string(sm.Mode),
			Message:   &msg,
		})
		l.userRecID = recID
		l.currentInput = sm.Blocks
	}
	l.progress.resetErrorCounters()
	return nil
}

func (l *loop) stopState() StopState {
	return StopState{
		Step:                  l.progress.steps,
		TotalUsage:            l.progress.totalUsage,
		Elapsed:               time.Since(l.started),
		ConsecutiveToolErrors: l.progress.consecutiveToolErrors,
		RepeatFailCount:       l.progress.repeatFailCount,
		Meta:                  l.meta,
	}
}

func (l *loop) snapshotForNextStep(mode stepMode) loopSnapshot {
	return loopSnapshot{
		Mode:                  mode,
		Step:                  l.progress.steps + 1,
		Budgets:               l.agent.budgets,
		Elapsed:               time.Since(l.started),
		TotalUsage:            l.progress.totalUsage,
		ConsecutiveToolErrors: l.progress.consecutiveToolErrors,
		RepeatFailCount:       l.progress.repeatFailCount,
		LastBatch:             l.progress.lastBatch,
		SubAgent:              l.subScope != nil,
	}
}

func (l *loop) recordUsage(u Usage) {
	if u.Total() == 0 {
		return
	}
	l.progress.totalUsage.Add(u)
	l.subScope.addUsage(u)
}

func (l *loop) appendRecord(ctx context.Context, rec Record) error {
	updated, err := appendRecord(ctx, l.store, l.sessionID, l.records, rec)
	if err != nil {
		return err
	}
	l.records = updated
	return nil
}

func (l *loop) maybeCompact(ctx context.Context, model string, sysPrompt SystemPrompt, tools []ToolSpec, keepFrom string) error {
	return l.applyCompact(ctx, model, sysPrompt, tools, keepFrom, "")
}

func (l *loop) forceCompact(ctx context.Context, model string, sysPrompt SystemPrompt, tools []ToolSpec, reason string) error {
	return l.applyCompact(ctx, model, sysPrompt, tools, l.userRecID, reason)
}

func (l *loop) applyCompact(ctx context.Context, model string, sysPrompt SystemPrompt, tools []ToolSpec, keepFrom, forceReason string) error {
	if model == "" {
		model = l.model
	}
	req := compactRequest{
		store:     l.store,
		sessionID: l.sessionID,
		step:      l.progress.steps,
		model:     model,
		sysPrompt: sysPrompt,
		tools:     tools,
		records:   l.records,
		lastUsage: l.lastUsage,
		meta:      l.meta,
		keepFrom:  keepFrom,
	}
	var (
		updated []Record
		cUsage  *Usage
		err     error
	)
	if forceReason != "" {
		updated, cUsage, err = l.agent.forceCompact(ctx, req, forceReason)
	} else {
		updated, cUsage, err = l.agent.maybeCompact(ctx, req)
	}
	if cUsage != nil {
		l.recordUsage(*cUsage)
	}
	if err != nil {
		return err
	}
	if len(updated) > len(l.records) {
		l.records = updated
	}
	return nil
}

func (l *loop) maybeScheduleAsyncCompact(ctx context.Context) {
	l.agent.scheduleAsyncCompact(ctx, compactRequest{
		store:     l.store,
		sessionID: l.sessionID,
		step:      l.progress.steps,
		model:     l.model,
		sysPrompt: l.lastSysPrompt,
		tools:     l.lastTools,
		records:   l.records,
		lastUsage: l.lastUsage,
		meta:      l.meta,
	})
}

// finish is the single terminal exit for a loop (normal completion, cancellation,
// or fatal error), emitting EventError (when non-cancelled) and EventRunEnd and
// assembling the final RunResult.
func (l *loop) finish(ctx context.Context, stopReason StopReason, err error) (*RunResult, error) {
	if err != nil {
		if errors.Is(err, context.Canceled) {
			stopReason = StopCancelled
		} else {
			stopReason = StopError
			kind, retryable := ClassifyError(err)
			l.agent.emit(ctx, Event{
				Type:      EventError,
				SessionID: l.sessionID,
				Step:      l.progress.steps,
				Error:     err.Error(),
				ErrorKind: kind,
				Retryable: retryable,
			})
		}
	} else if stopReason == "" {
		stopReason = StopEndTurn
	}

	var finalMsg *Message
	if err == nil && len(l.lastAssistant.Blocks) > 0 {
		msgCopy := l.lastAssistant
		finalMsg = &msgCopy
	}
	l.agent.emit(ctx, Event{
		Type:       EventRunEnd,
		SessionID:  l.sessionID,
		Step:       l.progress.steps,
		Message:    finalMsg,
		Usage:      &l.progress.totalUsage,
		StopReason: stopReason,
		DurationMs: time.Since(l.started).Milliseconds(),
	})

	res := &RunResult{
		RunID:           runIDFromContext(ctx),
		SessionID:       l.sessionID,
		Steps:           l.progress.steps,
		TotalUsage:      l.progress.totalUsage,
		LastInputTokens: l.lastUsage.PromptTokens(),
		ContextWindow:   l.agent.ContextWindow(),
		StopReason:      stopReason,
		Duration:        time.Since(l.started),
	}
	if err == nil || stopReason == StopCancelled {
		res.Message = l.lastAssistant
	}
	return res, err
}

// shouldSynthesizeSubAgentFinal reports whether a sub-agent that hit StopMaxSteps
// stopped mid-tool-loop without producing a final text answer and still has
// context/token headroom for a single tool-less synthesis turn.
func (l *loop) shouldSynthesizeSubAgentFinal(ctx context.Context, reason StopReason) bool {
	if l.subScope == nil || reason != StopMaxSteps {
		return false
	}
	if ctx.Err() != nil || l.subScope.isBudgetExceeded() {
		return false
	}
	if len(l.lastAssistant.ToolCalls()) == 0 && strings.TrimSpace(l.lastAssistant.Text()) != "" {
		return false
	}
	return len(l.records) > 0
}

// appendEphemeralReminder attaches per-run/per-step dynamic context as an ephemeral
// tail user message so SystemPrompt and all prior persisted Messages remain byte-identical
// for prompt caching across steps and runs.
func appendEphemeralReminder(msgs []Message, reminder string) []Message {
	if reminder == "" {
		return msgs
	}
	out := make([]Message, len(msgs), len(msgs)+1)
	copy(out, msgs)
	out = append(out, Message{
		Role:      RoleUser,
		Blocks:    []ContentBlock{TextBlock(reminder)},
		Ephemeral: true,
	})
	return out
}

func nextRecordSeq(records []Record) int64 {
	var maxSeq int64
	for _, r := range records {
		if r.Seq > maxSeq {
			maxSeq = r.Seq
		}
	}
	if n := int64(len(records)); n > maxSeq {
		return n + 1
	}
	return maxSeq + 1
}

func appendRecord(ctx context.Context, store SessionStore, sessionID string, records []Record, rec Record) ([]Record, error) {
	if rec.Seq <= 0 {
		rec.Seq = nextRecordSeq(records)
	}
	if err := store.Append(ctx, sessionID, rec); err != nil {
		return records, err
	}
	return append(records, rec), nil
}

func latestUserInputBlocks(records []Record) []ContentBlock {
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind == RecordMessage && r.Message != nil && r.Message.Role == RoleUser {
			return r.Message.Blocks
		}
	}
	return nil
}

func cloneMeta(src map[string]any) map[string]any {
	out := map[string]any{}
	maps.Copy(out, src)
	return out
}
