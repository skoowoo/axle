package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Run executes the core agent loop:
// Session -> Context/Compact -> Model Stream -> Tool Dispatch (concurrent read-only, sequential write) -> Repeat.
func (e *Agent) Run(ctx context.Context, in RunInput) (runRes *RunResult, runErr error) {
	store := e.sessions
	if in.NoPersist {
		store = NewMemorySessionStore()
	}
	return e.run(ctx, store, in.NoPersist, in)
}

func (e *Agent) run(ctx context.Context, store SessionStore, ephemeral bool, in RunInput) (runRes *RunResult, runErr error) {
	started := time.Now()
	runID := uuid.NewString()
	model := e.model
	if in.Model != "" && in.Model != "default" {
		model = in.Model
	}
	reasoning := NormalizeReasoningEffort(e.reasoning)
	if parsed, ok := ParseReasoningEffort(string(in.Reasoning)); ok {
		reasoning = parsed
	}
	runReminder := strings.TrimSpace(in.Reminder)
	meta := map[string]any{}
	maps.Copy(meta, in.Meta)
	ctx, rc := withRunContext(ctx, runID, in.SessionID, in.Sink, in.Approver, meta)

	var unlock func()
	if !ephemeral && in.SessionID != "" {
		var lerr error
		unlock, lerr = e.lockSession(ctx, in.SessionID)
		if lerr != nil {
			return nil, lerr
		}
		defer unlock()
	}

	sessionID, err := store.OpenOrCreate(ctx, in.SessionID, SessionMeta{
		Cwd:   e.cwd,
		Model: model,
		Meta:  meta,
	})
	if err != nil {
		return nil, err
	}
	rc.sessionID = sessionID
	if !ephemeral && unlock == nil {
		var lerr error
		unlock, lerr = e.lockSession(ctx, sessionID)
		if lerr != nil {
			return nil, lerr
		}
		defer unlock()
	}

	// Snapshot skills and project context once per Run to avoid repeated disk IO
	// and keep StaticPrefix stable across steps for prompt caching.
	runSkills := e.collectSkills(ctx)
	var projectCtx string
	if e.projectContext != nil {
		projectCtx = e.projectContext.Load(ctx, e.cwd)
	}

	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if activeCheckpoint(records) != nil {
		return nil, ErrSessionSuspended
	}

	if len(e.turnReminders) > 0 {
		var parts []string
		if runReminder != "" {
			parts = append(parts, runReminder)
		}
		tState := TurnState{
			SessionID: sessionID,
			Cwd:       e.cwd,
			Input:     in.Blocks,
			Records:   records,
			Meta:      meta,
		}
		for _, tr := range e.turnReminders {
			chunk, rerr := tr.Remind(ctx, tState)
			if rerr != nil {
				return nil, rerr
			}
			if trimmed := strings.TrimSpace(chunk); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		runReminder = strings.Join(parts, "\n\n")
	}

	var totalUsage Usage

	prePrompt, err := e.promptComposer.Compose(ctx, PromptState{
		Cwd:                e.cwd,
		ExtraWritableDirs:  e.extraWritableDirs,
		Instructions:       e.instructions,
		ProjectContext:     projectCtx,
		Skills:             runSkills,
		MaxToolConcurrency: e.maxToolConcurrency,
		Meta:               meta,
	})
	if err != nil {
		return nil, err
	}
	records, compactUsage, err := e.maybeCompact(ctx, store, sessionID, 0, model, prePrompt, nil, records, Usage{}, meta, "")
	if err != nil {
		return nil, err
	}
	if compactUsage != nil {
		totalUsage.Add(*compactUsage)
		subAgentScopeFromContext(ctx).addUsage(*compactUsage)
	}

	userMsg := Message{
		ID:        uuid.NewString(),
		Role:      RoleUser,
		Blocks:    in.Blocks,
		CreatedAt: time.Now(),
		Meta:      meta,
	}
	userRecID := uuid.NewString()
	records, err = appendRecord(ctx, store, sessionID, records, Record{
		ID:        userRecID,
		Kind:      RecordMessage,
		Message:   &userMsg,
		CreatedAt: time.Now(),
	})
	if err != nil {
		return nil, err
	}

	e.emit(ctx, Event{Type: EventRunStart, SessionID: sessionID, Status: "working", Meta: meta})
	sq := e.registerActiveRun(sessionID)
	defer e.unregisterActiveRun(sessionID, sq)

	return e.runLoop(ctx, loopState{
		started:        started,
		store:          store,
		sessionID:      sessionID,
		model:          model,
		reasoning:      reasoning,
		runReminder:    runReminder,
		responseFormat: in.ResponseFormat,
		projectCtx:     projectCtx,
		runSkills:      runSkills,
		meta:           meta,
		records:        records,
		userRecID:      userRecID,
		currentInput:   in.Blocks,
		totalUsage:     totalUsage,
		sq:             sq,
	})
}

type loopState struct {
	started        time.Time
	store          SessionStore
	sessionID      string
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
	totalUsage     Usage
	sq             *steerQueue
}

func (e *Agent) runLoop(ctx context.Context, st loopState) (*RunResult, error) {
	started := st.started
	store := st.store
	sessionID := st.sessionID
	model := st.model
	reasoning := st.reasoning
	runReminder := st.runReminder
	projectCtx := st.projectCtx
	runSkills := st.runSkills
	meta := st.meta
	records := st.records
	userRecID := st.userRecID
	currentInput := st.currentInput
	totalUsage := st.totalUsage
	sq := st.sq

	subScope := subAgentScopeFromContext(ctx)
	usageAcc := newUsageAccumulator(e.maxTotalTokens)
	var lastUsage Usage
	var lastAssistant Message
	stopReason := StopEndTurn
	steps := 0
	consecutiveToolErrors := 0
	lastFailSig := ""
	repeatFailCount := 0

	for {
		if err := ctx.Err(); err != nil {
			stopReason = StopCancelled
			e.emit(ctx, Event{
				Type:       EventRunEnd,
				SessionID:  sessionID,
				Step:       steps,
				Usage:      &totalUsage,
				StopReason: stopReason,
				DurationMs: time.Since(started).Milliseconds(),
			})
			return &RunResult{
				RunID:           runIDFromContext(ctx),
				SessionID:       sessionID,
				Message:         lastAssistant,
				Steps:           steps,
				TotalUsage:      totalUsage,
				LastInputTokens: lastUsage.PromptTokens(),
				ContextWindow:   e.ContextWindow(),
				StopReason:      stopReason,
				Duration:        time.Since(started),
			}, err
		}

		if subScope.isBudgetExceeded() {
			stopReason = StopTokenBudget
			break
		}
		if stop, reason := e.stopCondition.ShouldStop(ctx, StopState{
			Step:                  steps,
			TotalUsage:            totalUsage,
			Elapsed:               time.Since(started),
			ConsecutiveToolErrors: consecutiveToolErrors,
			Meta:                  meta,
		}); stop {
			stopReason = reason
			break
		}
		steps++
		e.emit(ctx, Event{Type: EventStepStart, SessionID: sessionID, Step: steps, Status: "thinking"})

		tools, err := e.resolveTools(ctx, steps, sessionID, len(runSkills) > 0, HasCompactedOrPrunedHistory(records), meta)
		if err != nil {
			return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		specs := make([]ToolSpec, 0, len(tools))
		toolMap := make(map[string]Tool, len(tools))
		for _, t := range tools {
			sp := t.Spec()
			specs = append(specs, sp)
			toolMap[sp.Name] = t
		}

		sysPrompt, msgs, reminder, updatedRecs, cUsage, err := e.prepareContext(ctx, store, sessionID, steps, model, runReminder, projectCtx, runSkills, currentInput, records, lastUsage, repeatFailCount, consecutiveToolErrors, specs, meta, userRecID)
		if err != nil {
			return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		records = updatedRecs
		if cUsage != nil {
			totalUsage.Add(*cUsage)
			subScope.addUsage(*cUsage)
		}

		req := ModelRequest{
			SessionID:      sessionID,
			Model:          model,
			System:         sysPrompt,
			Messages:       msgs,
			Tools:          specs,
			Reasoning:      reasoning,
			MaxTokens:      e.maxTokens,
			ResponseFormat: st.responseFormat,
			Meta:           meta,
		}

		stepStarted := time.Now()
		assistantMsg, stepUsage, sr, ttftMs, err := e.callModel(ctx, sessionID, steps, stepStarted, req)
		if err != nil && isContextOverflow(err) && e.compactor != nil {
			// Reactive compaction fallback when the provider rejects the prompt as too long.
			compactedRecs, rcUsage, cerr := e.forceCompact(ctx, store, sessionID, steps, model, sysPrompt, specs, records, lastUsage, meta, userRecID, "context_overflow")
			if cerr == nil && len(compactedRecs) > len(records) {
				records = compactedRecs
				if rcUsage != nil {
					totalUsage.Add(*rcUsage)
					subScope.addUsage(*rcUsage)
				}
				if newMsgs, perr := e.historyView.Project(ctx, records); perr == nil {
					req.Messages = appendEphemeralReminder(newMsgs, reminder)
					stepStarted = time.Now()
					assistantMsg, stepUsage, sr, ttftMs, err = e.callModel(ctx, sessionID, steps, stepStarted, req)
				}
			}
		}
		if err != nil {
			return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		lastUsage = stepUsage
		totalUsage.Add(stepUsage)
		subScope.addUsage(stepUsage)
		lastAssistant = assistantMsg
		if sr != "" {
			stopReason = sr
		}

		records, err = appendRecord(ctx, store, sessionID, records, Record{
			ID:        uuid.NewString(),
			Kind:      RecordMessage,
			Message:   &assistantMsg,
			CreatedAt: time.Now(),
		})
		if err != nil {
			return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		e.emit(ctx, Event{
			Type:       EventStepEnd,
			SessionID:  sessionID,
			Step:       steps,
			Message:    &assistantMsg,
			Usage:      &stepUsage,
			DurationMs: time.Since(stepStarted).Milliseconds(),
			TTFTMs:     ttftMs,
		})

		calls := assistantMsg.ToolCalls()
		if len(calls) == 0 {
			steered := sq.drainOrClose()
			if len(steered) == 0 {
				break
			}
			for _, sm := range steered {
				records, userRecID, err = e.appendSteerMessage(ctx, store, sessionID, steps, records, sm)
				if err != nil {
					return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
				}
				currentInput = sm.Blocks
			}
			consecutiveToolErrors = 0
			lastFailSig = ""
			repeatFailCount = 0
			continue
		}

		usageAcc.setParentUsage(totalUsage)
		resultBlocks, suspSig, err := e.dispatchTools(ctx, sessionID, steps, toolMap, calls, sq, usageAcc)
		totalUsage.Add(usageAcc.drainSubUsage())
		if suspSig != nil {
			return e.persistSuspend(ctx, store, sessionID, steps, started, lastAssistant, totalUsage, lastUsage, records, suspendPersistInput{
				Kind:           suspSig.Kind,
				Call:           suspSig.Call,
				Err:            suspSig.Err,
				AssistantMsgID: assistantMsg.ID,
				Completed:      suspSig.Completed,
				Remaining:      suspSig.Remaining,
				OriginalOrder:  suspSig.OriginalOrder,
				Model:          model,
				Reasoning:      reasoning,
				Reminder:       runReminder,
				ResponseFormat: st.responseFormat,
				KeepFrom:       userRecID,
				Meta:           meta,
			})
		}

		toolMsg := Message{
			ID:        uuid.NewString(),
			Role:      RoleTool,
			Blocks:    resultBlocks,
			CreatedAt: time.Now(),
		}
		updated, appendErr := appendRecord(ctx, store, sessionID, records, Record{
			ID:        uuid.NewString(),
			Kind:      RecordMessage,
			Message:   &toolMsg,
			CreatedAt: time.Now(),
		})
		if appendErr != nil {
			return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, appendErr)
		}
		records = updated
		if err != nil {
			return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}

		// Inject any mid-run interrupt steering messages at the tool boundary so the
		// model sees them on the very next step.
		if steered := sq.drainInterrupt(); len(steered) > 0 {
			for _, sm := range steered {
				records, userRecID, err = e.appendSteerMessage(ctx, store, sessionID, steps, records, sm)
				if err != nil {
					return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
				}
				currentInput = sm.Blocks
			}
			consecutiveToolErrors = 0
			lastFailSig = ""
			repeatFailCount = 0
			continue
		}

		if allFailed, sig := toolBatchErrorSignature(calls, resultBlocks); allFailed {
			consecutiveToolErrors++
			if sig == lastFailSig {
				repeatFailCount++
			} else {
				lastFailSig = sig
				repeatFailCount = 1
			}
			if e.doomLoopLimit > 0 && repeatFailCount >= e.doomLoopLimit {
				stopReason = StopDoomLoop
				e.emit(ctx, Event{
					Type:      EventStatus,
					SessionID: sessionID,
					Step:      steps,
					Status:    fmt.Sprintf("stopped: repeated failing tool call (%d times)", repeatFailCount),
				})
				break
			}
		} else {
			consecutiveToolErrors = 0
			lastFailSig = ""
			repeatFailCount = 0
		}
	}

	var finalMsg *Message
	if len(lastAssistant.Blocks) > 0 {
		msgCopy := lastAssistant
		finalMsg = &msgCopy
	}
	e.emit(ctx, Event{
		Type:       EventRunEnd,
		SessionID:  sessionID,
		Step:       steps,
		Message:    finalMsg,
		Usage:      &totalUsage,
		StopReason: stopReason,
		DurationMs: time.Since(started).Milliseconds(),
	})

	return &RunResult{
		RunID:           runIDFromContext(ctx),
		SessionID:       sessionID,
		Message:         lastAssistant,
		Steps:           steps,
		TotalUsage:      totalUsage,
		LastInputTokens: lastUsage.PromptTokens(),
		ContextWindow:   e.ContextWindow(),
		StopReason:      stopReason,
		Duration:        time.Since(started),
	}, nil
}

func (e *Agent) prepareContext(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	model, runReminder string,
	projectCtx string,
	skills []SkillMeta,
	inputBlocks []ContentBlock,
	records []Record,
	lastUsage Usage,
	repeatFailCount int,
	consecutiveToolErrors int,
	tools []ToolSpec,
	meta map[string]any,
	keepFrom string,
) (SystemPrompt, []Message, string, []Record, *Usage, error) {
	sysPrompt, err := e.promptComposer.Compose(ctx, PromptState{
		Cwd:                e.cwd,
		ExtraWritableDirs:  e.extraWritableDirs,
		Instructions:       e.instructions,
		ProjectContext:     projectCtx,
		Skills:             skills,
		Tools:              tools,
		MaxToolConcurrency: e.maxToolConcurrency,
		Meta:               meta,
	})
	if err != nil {
		return SystemPrompt{}, nil, "", records, nil, err
	}

	var reminderParts []string
	if trimmed := strings.TrimSpace(runReminder); trimmed != "" {
		reminderParts = append(reminderParts, trimmed)
	}
	if len(e.stepReminders) > 0 {
		sState := StepState{
			SessionID: sessionID,
			Step:      step,
			Cwd:       e.cwd,
			Input:     inputBlocks,
			Records:   records,
			Meta:      meta,
		}
		for _, sr := range e.stepReminders {
			chunk, serr := sr.Remind(ctx, sState)
			if serr != nil {
				return SystemPrompt{}, nil, "", records, nil, serr
			}
			if trimmed := strings.TrimSpace(chunk); trimmed != "" {
				reminderParts = append(reminderParts, trimmed)
			}
		}
	}
	if wrapReminder := stepBudgetReminder(step, e.maxSteps); wrapReminder != "" {
		reminderParts = append(reminderParts, wrapReminder)
	}
	if doomReminder := doomLoopWarningReminder(repeatFailCount, e.doomLoopLimit); doomReminder != "" {
		reminderParts = append(reminderParts, doomReminder)
	} else if consecutiveToolErrors >= 3 && consecutiveToolErrors%3 == 0 {
		reminderParts = append(reminderParts, fmt.Sprintf("Consecutive failure notice: tool calls have failed %d steps in a row. Pause to check the root cause and consider a different approach before retrying.", consecutiveToolErrors))
	}
	var reminder string
	if len(reminderParts) > 0 {
		reminder = "<system-reminder>\n" + strings.Join(reminderParts, "\n\n") + "\n</system-reminder>"
	}

	records, compactUsage, err := e.maybeCompact(ctx, store, sessionID, step, model, sysPrompt, tools, records, lastUsage, meta, keepFrom)
	if err != nil {
		return SystemPrompt{}, nil, "", records, compactUsage, err
	}

	msgs, err := e.historyView.Project(ctx, records)
	if err != nil {
		return SystemPrompt{}, nil, "", records, compactUsage, err
	}
	msgs = appendEphemeralReminder(msgs, reminder)
	return sysPrompt, msgs, reminder, records, compactUsage, nil
}

func stepBudgetReminder(step, maxSteps int) string {
	if maxSteps <= 1 || step <= 0 {
		return ""
	}
	if step >= maxSteps {
		return fmt.Sprintf("Step budget notice: this is the final step (%d of %d). Do not call any more tools; deliver your complete, concise final answer now based on everything gathered so far.", step, maxSteps)
	}
	if maxSteps >= 4 && step == maxSteps-1 {
		return fmt.Sprintf("Step budget notice: this is step %d of %d (1 step remaining after this). Finish any final verification now and prepare to present your complete final answer on the next step.", step, maxSteps)
	}
	if maxSteps >= 16 && step == maxSteps-4 {
		return fmt.Sprintf("Step budget notice: this is step %d of %d (4 steps remaining). Start converging: avoid repeating already-verified checks, wrap up remaining verification, and prepare your final answer.", step, maxSteps)
	}
	return ""
}

func doomLoopWarningReminder(repeatFailCount, doomLoopLimit int) string {
	if doomLoopLimit >= 2 && repeatFailCount == doomLoopLimit-1 {
		return fmt.Sprintf("Failure repetition notice: the exact same failing tool call has failed %d consecutive times; repeating it once more will reach the doom-loop limit (%d) and stop this run.", repeatFailCount, doomLoopLimit)
	}
	return ""
}

// appendEphemeralReminder attaches per-turn/per-step dynamic context as an ephemeral
// tail user message so SystemPrompt and all prior persisted Messages remain byte-identical
// for prompt caching across steps and turns.
func appendEphemeralReminder(msgs []Message, reminder string) []Message {
	if reminder == "" {
		return msgs
	}
	out := make([]Message, len(msgs), len(msgs)+1)
	copy(out, msgs)
	out = append(out, Message{
		Role:   RoleUser,
		Blocks: []ContentBlock{TextBlock(reminder)},
		Meta:   map[string]any{"ephemeral": true},
	})
	return out
}

func (e *Agent) appendSteerMessage(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	records []Record,
	sm steerMessage,
) ([]Record, string, error) {
	msg := Message{
		ID:        uuid.NewString(),
		Role:      RoleUser,
		Blocks:    sm.Blocks,
		CreatedAt: time.Now(),
	}
	recID := uuid.NewString()
	updated, err := appendRecord(ctx, store, sessionID, records, Record{
		ID:        recID,
		Kind:      RecordMessage,
		Message:   &msg,
		CreatedAt: time.Now(),
		Meta:      map[string]any{"steerMode": string(sm.Mode)},
	})
	if err != nil {
		return records, "", err
	}
	e.emit(ctx, Event{
		Type:      EventSteer,
		SessionID: sessionID,
		Step:      step,
		Status:    string(sm.Mode),
		Message:   &msg,
	})
	return updated, recID, nil
}

func (e *Agent) failRun(ctx context.Context, sessionID string, steps int, totalUsage Usage, lastInput int, started time.Time, err error) (*RunResult, error) {
	kind, retryable := ClassifyError(err)
	e.emit(ctx, Event{
		Type:      EventError,
		SessionID: sessionID,
		Step:      steps,
		Error:     err.Error(),
		ErrorKind: kind,
		Retryable: retryable,
	})
	e.emit(ctx, Event{Type: EventRunEnd, SessionID: sessionID, Step: steps, Usage: &totalUsage, StopReason: StopError, DurationMs: time.Since(started).Milliseconds()})
	return &RunResult{
		RunID:           runIDFromContext(ctx),
		SessionID:       sessionID,
		Steps:           steps,
		TotalUsage:      totalUsage,
		LastInputTokens: lastInput,
		ContextWindow:   e.ContextWindow(),
		StopReason:      StopError,
		Duration:        time.Since(started),
	}, err
}

func appendRecord(ctx context.Context, store SessionStore, sessionID string, records []Record, rec Record) ([]Record, error) {
	if rec.Seq <= 0 {
		rec.Seq = int64(len(records) + 1)
	}
	if err := store.Append(ctx, sessionID, rec); err != nil {
		return records, err
	}
	return append(records, rec), nil
}

func resolveProviderID(providerID, modelSpec string) string {
	if prov, _, ok := strings.Cut(modelSpec, "/"); ok && prov != "" {
		return prov
	}
	if providerID != "" && providerID != "router" {
		return providerID
	}
	return ""
}

func (e *Agent) callModel(ctx context.Context, sessionID string, step int, stepStarted time.Time, req ModelRequest) (Message, Usage, string, int64, error) {
	e.mu.RLock()
	prov := e.provider
	e.mu.RUnlock()

	effectiveModel := req.Model
	streamFn := StreamFunc(func(ctx context.Context, r ModelRequest) (ModelStream, error) {
		effectiveModel = r.Model
		return prov.Stream(ctx, r)
	})
	for i := len(e.modelInterceptors) - 1; i >= 0; i-- {
		streamFn = e.modelInterceptors[i](streamFn)
	}

	for attempt := 0; ; attempt++ {
		effectiveModel = req.Model
		stream, err := streamFn(ctx, req)
		if err != nil {
			if !e.waitRetry(ctx, sessionID, step, attempt, err) {
				return Message{}, Usage{}, "", 0, err
			}
			continue
		}

		sigProvider := resolveProviderID(prov.ID(), effectiveModel)
		msg, usage, stopReason, ttftMs, emittedAny, serr := e.consumeStream(ctx, stream, sessionID, step, stepStarted, effectiveModel, sigProvider)
		_ = stream.Close()
		if serr == nil {
			return msg, usage, stopReason, ttftMs, nil
		}
		// Only retry mid-stream failures if nothing was emitted to the caller yet.
		if !emittedAny && e.waitRetry(ctx, sessionID, step, attempt, serr) {
			continue
		}
		return Message{}, usage, "", ttftMs, serr
	}
}

func (e *Agent) waitRetry(ctx context.Context, sessionID string, step, attempt int, err error) bool {
	if e.retry == nil || ctx.Err() != nil {
		return false
	}
	dec := e.retry.Decide(attempt, err)
	if !dec.Retry {
		return false
	}
	status := fmt.Sprintf("retrying model call (attempt %d, waiting %s): %s",
		attempt+1, dec.Delay.Round(time.Millisecond), strings.TrimSpace(err.Error()))
	e.emit(ctx, Event{
		Type:      EventStatus,
		SessionID: sessionID,
		Step:      step,
		Status:    status,
	})
	if dec.Delay <= 0 {
		return true
	}
	timer := time.NewTimer(dec.Delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (e *Agent) consumeStream(ctx context.Context, stream ModelStream, sessionID string, step int, stepStarted time.Time, model, sigProvider string) (Message, Usage, string, int64, bool, error) {
	var textBuf, thoughtBuf strings.Builder
	var thoughtSig string
	var calls []ToolCall
	var usage Usage
	var stopReason string
	var ttftMs int64
	gotFirstToken := false
	emittedAny := false

	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Message{}, usage, "", ttftMs, emittedAny, err
		}
		switch ev.Type {
		case ModelEventTextDelta:
			if ev.Delta != "" {
				emittedAny = true
				if !gotFirstToken {
					gotFirstToken = true
					ttftMs = time.Since(stepStarted).Milliseconds()
				}
				textBuf.WriteString(ev.Delta)
				e.emit(ctx, Event{Type: EventTextDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case ModelEventThoughtDelta:
			if ev.Delta != "" {
				emittedAny = true
				if !gotFirstToken {
					gotFirstToken = true
					ttftMs = time.Since(stepStarted).Milliseconds()
				}
				thoughtBuf.WriteString(ev.Delta)
				e.emit(ctx, Event{Type: EventThoughtDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case ModelEventToolCall:
			if ev.ToolCall != nil {
				emittedAny = true
				c := *ev.ToolCall
				if ev.Signature != "" {
					if c.Meta == nil {
						c.Meta = map[string]any{}
					}
					c.Meta["signature"] = ev.Signature
					if sigProvider != "" {
						c.Meta["signatureProvider"] = sigProvider
					}
				}
				calls = append(calls, c)
			}
		case ModelEventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
		case ModelEventDone:
			if ev.StopReason != "" {
				stopReason = normalizeModelStopReason(ev.StopReason)
			}
		}
	}

	if usage.Total() > 0 {
		e.emit(ctx, Event{
			Type:       EventUsage,
			SessionID:  sessionID,
			Step:       step,
			Usage:      &usage,
			DurationMs: time.Since(stepStarted).Milliseconds(),
			TTFTMs:     ttftMs,
		})
	}

	var blocks []ContentBlock
	if thoughtBuf.Len() > 0 {
		blocks = append(blocks, ContentBlock{
			Type:              BlockThought,
			Thought:           thoughtBuf.String(),
			Signature:         thoughtSig,
			SignatureProvider: sigProvider,
		})
	}
	if textBuf.Len() > 0 {
		tb := TextBlock(textBuf.String())
		if thoughtBuf.Len() == 0 && thoughtSig != "" {
			tb.Signature = thoughtSig
			tb.SignatureProvider = sigProvider
		}
		blocks = append(blocks, tb)
	}
	for i := range calls {
		c := calls[i]
		sig := ""
		sp := ""
		if c.Meta != nil {
			sig, _ = c.Meta["signature"].(string)
			sp, _ = c.Meta["signatureProvider"].(string)
		}
		if sig != "" && sp == "" {
			sp = sigProvider
		}
		blocks = append(blocks, ContentBlock{
			Type:              BlockToolCall,
			ToolCall:          &c,
			Signature:         sig,
			SignatureProvider: sp,
		})
	}

	msg := Message{
		ID:        uuid.NewString(),
		Role:      RoleAssistant,
		Blocks:    blocks,
		Model:     model,
		Usage:     &usage,
		CreatedAt: time.Now(),
	}
	return msg, usage, stopReason, ttftMs, emittedAny, nil
}

// normalizeModelStopReason maps provider-native finish reasons (OpenAI "stop"/"length",
// Gemini "stop"/"safety", Anthropic "end_turn"/"max_tokens") onto runtime.Stop* constants.
func normalizeModelStopReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "end_turn", "stop", "stop_sequence":
		return StopEndTurn
	case "max_tokens", "length":
		return StopMaxTokens
	case "tool_use", "tool_calls":
		return "tool_use"
	case "refusal", "content_filter", "safety", "recitation", "prohibited_content":
		return StopRefusal
	default:
		return strings.TrimSpace(raw)
	}
}
