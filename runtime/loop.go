package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Run executes the core agent loop:
// Session -> Context/Compact -> Model Stream -> Tool Dispatch (concurrent read-only, sequential write) -> Repeat.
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
		sessionID:      sessionID,
		model:          model,
		reasoning:      reasoning,
		responseFormat: in.ResponseFormat,
		meta:           meta,
		records:        records,
		currentInput:   in.Blocks,
	})

	// Compact prior history before collecting run reminders and appending the new
	// user message so reminders (such as lexical recall cues) see the post-compact state.
	prePrompt, err := l.composeSystemPrompt(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := l.maybeCompact(ctx, prePrompt, nil, ""); err != nil {
		return nil, err
	}

	runReminder, err := a.collectRunReminder(ctx, sessionID, in.Reminder, in.Blocks, l.records, meta)
	if err != nil {
		return nil, err
	}
	l.runReminder = runReminder

	userMsg := Message{
		ID:        uuid.NewString(),
		Role:      RoleUser,
		Blocks:    in.Blocks,
		CreatedAt: time.Now(),
		Meta:      meta,
	}
	userRecID := uuid.NewString()
	if err := l.appendRecord(ctx, Record{
		ID:        userRecID,
		Kind:      RecordMessage,
		Message:   &userMsg,
		CreatedAt: time.Now(),
	}); err != nil {
		return nil, err
	}
	l.userRecID = userRecID

	a.emit(ctx, Event{Type: EventRunStart, SessionID: sessionID, Status: "working", Meta: meta})
	if !ephemeral {
		l.sq = a.active.register(sessionID)
		defer a.active.unregister(sessionID, l.sq)
	}

	res, err := l.run(ctx)
	if err == nil && !ephemeral && res != nil && res.StopReason == StopEndTurn {
		l.maybeScheduleAsyncCompact(ctx)
	}
	return res, err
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

type loopConfig struct {
	started        time.Time
	store          SessionStore
	sessionID      string
	model          string
	reasoning      ReasoningEffort
	runReminder    string
	responseFormat *ResponseFormat
	meta           map[string]any
	records        []Record
	userRecID      string
	currentInput   []ContentBlock
	sq             *steerQueue
}

// loop represents one concrete execution of Agent.Run or Agent.Resume, holding
// all mutable per-run state while keeping Agent itself stateless across sessions.
type loop struct {
	agent          *Agent
	store          SessionStore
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

	totalUsage            Usage
	lastUsage             Usage
	lastAssistant         Message
	lastSysPrompt         SystemPrompt
	lastTools             []ToolSpec
	steps                 int
	stopReason            StopReason
	consecutiveToolErrors int
	lastFailSig           string
	repeatFailCount       int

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
		stopReason:     StopEndTurn,
		sq:             cfg.sq,
		subScope:       subAgentScopeFromContext(ctx),
		usageAcc:       newUsageAccumulator(a.maxTotalTokens),
	}
}

func (l *loop) run(ctx context.Context) (*RunResult, error) {
	for {
		if err := ctx.Err(); err != nil {
			return l.finish(ctx, "", err)
		}
		if l.subScope.isBudgetExceeded() {
			return l.finish(ctx, StopTokenBudget, nil)
		}
		if stop, reason := l.agent.stopCondition.ShouldStop(ctx, l.stopState()); stop {
			if l.shouldSynthesizeSubAgentFinal(ctx, reason) {
				l.synthesizeSubAgentFinal(ctx)
			}
			return l.finish(ctx, reason, nil)
		}

		done, res, err := l.step(ctx)
		if res != nil || err != nil {
			return res, err
		}
		if done {
			return l.finish(ctx, l.stopReason, nil)
		}
	}
}

func (l *loop) step(ctx context.Context) (done bool, res *RunResult, err error) {
	l.steps++
	l.agent.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.steps, Status: "thinking"})

	specs, toolMap, err := l.resolveStepTools(ctx, l.steps)
	if err != nil {
		out, ferr := l.finish(ctx, StopError, err)
		return true, out, ferr
	}

	prevLen := len(l.records)
	sysPrompt, msgs, reminder, err := l.prepareStepContext(ctx, specs)
	if err != nil {
		out, ferr := l.finish(ctx, StopError, err)
		return true, out, ferr
	}
	if len(l.records) > prevLen {
		// In-step compaction may unlock dynamic tools (such as recall_history);
		// refresh tools and system prompt before calling the model on this step.
		newSpecs, newToolMap, rerr := l.resolveStepTools(ctx, l.steps)
		if rerr != nil {
			out, ferr := l.finish(ctx, StopError, rerr)
			return true, out, ferr
		}
		if !sameToolSpecNames(specs, newSpecs) {
			specs, toolMap = newSpecs, newToolMap
			sysPrompt, err = l.composeSystemPrompt(ctx, specs)
			if err != nil {
				out, ferr := l.finish(ctx, StopError, err)
				return true, out, ferr
			}
		}
	}
	l.lastSysPrompt = sysPrompt
	l.lastTools = specs

	req := ModelRequest{
		SessionID:      l.sessionID,
		Model:          l.model,
		System:         sysPrompt,
		Messages:       msgs,
		Tools:          specs,
		Reasoning:      l.reasoning,
		MaxTokens:      l.agent.maxTokens,
		ResponseFormat: l.responseFormat,
		Meta:           l.meta,
	}

	stepStarted := time.Now()
	outcome, err := l.callModelWithOverflowFallback(ctx, stepStarted, req, reminder, &specs, &toolMap)
	if err != nil {
		out, ferr := l.finish(ctx, StopError, err)
		return true, out, ferr
	}

	l.lastUsage = outcome.Usage
	l.recordUsage(outcome.Usage)
	l.lastAssistant = outcome.Message
	if outcome.StopReason != "" {
		l.stopReason = outcome.StopReason
	} else {
		l.stopReason = StopEndTurn
	}

	if err := l.appendRecord(ctx, Record{
		ID:        uuid.NewString(),
		Kind:      RecordMessage,
		Message:   &outcome.Message,
		CreatedAt: time.Now(),
	}); err != nil {
		out, ferr := l.finish(ctx, StopError, err)
		return true, out, ferr
	}
	l.agent.emit(ctx, Event{
		Type:       EventStepEnd,
		SessionID:  l.sessionID,
		Step:       l.steps,
		Message:    &outcome.Message,
		Usage:      &outcome.Usage,
		DurationMs: time.Since(stepStarted).Milliseconds(),
		TTFTMs:     outcome.TTFTMs,
	})

	calls := outcome.Message.ToolCalls()
	if len(calls) == 0 {
		return l.handleNoToolCalls(ctx)
	}
	return l.handleToolCalls(ctx, toolMap, calls, outcome.Message.ID)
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
		MaxToolConcurrency: l.agent.maxToolConcurrency,
		Meta:               l.meta,
	})
}

func (l *loop) prepareStepContext(ctx context.Context, tools []ToolSpec) (SystemPrompt, []Message, string, error) {
	sysPrompt, err := l.composeSystemPrompt(ctx, tools)
	if err != nil {
		return SystemPrompt{}, nil, "", err
	}

	reminder, err := l.buildStepReminder(ctx)
	if err != nil {
		return SystemPrompt{}, nil, "", err
	}

	if err := l.maybeCompact(ctx, sysPrompt, tools, l.userRecID); err != nil {
		return SystemPrompt{}, nil, "", err
	}

	msgs, err := l.agent.historyView.Messages(ctx, l.records)
	if err != nil {
		return SystemPrompt{}, nil, "", err
	}
	msgs = appendEphemeralReminder(msgs, reminder)
	return sysPrompt, msgs, reminder, nil
}

func (l *loop) buildStepReminder(ctx context.Context) (string, error) {
	var parts []string
	if trimmed := strings.TrimSpace(l.runReminder); trimmed != "" {
		parts = append(parts, trimmed)
	}
	if len(l.agent.stepReminders) > 0 {
		sState := ReminderState{
			SessionID: l.sessionID,
			Step:      l.steps,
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
	if wrapReminder := stepBudgetReminder(l.steps, l.agent.maxSteps); wrapReminder != "" {
		parts = append(parts, wrapReminder)
	}
	if doomReminder := repeatFailWarningReminder(l.repeatFailCount, l.agent.repeatFailLimit); doomReminder != "" {
		parts = append(parts, doomReminder)
	} else if l.consecutiveToolErrors >= 3 && l.consecutiveToolErrors%3 == 0 {
		parts = append(parts, fmt.Sprintf("Consecutive failure notice: tool calls have failed %d steps in a row. Pause to check the root cause and consider a different approach before retrying.", l.consecutiveToolErrors))
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "<system-reminder>\n" + strings.Join(parts, "\n\n") + "\n</system-reminder>", nil
}

func (l *loop) callModelWithOverflowFallback(
	ctx context.Context,
	stepStarted time.Time,
	req ModelRequest,
	reminder string,
	specs *[]ToolSpec,
	toolMap *map[string]Tool,
) (modelCallOutcome, error) {
	outcome, err := l.agent.callModel(ctx, l.sessionID, l.steps, stepStarted, req)
	if err == nil || !isContextOverflow(err) || len(l.records) == 0 {
		return outcome, err
	}

	// Reactive compaction fallback when the provider rejects the prompt as too long.
	prevLen := len(l.records)
	if cerr := l.forceCompact(ctx, req.System, req.Tools, "context_overflow"); cerr != nil || len(l.records) <= prevLen {
		return outcome, err
	}
	if specs != nil {
		if newSpecs, newToolMap, rerr := l.resolveStepTools(ctx, l.steps); rerr == nil && !sameToolSpecNames(req.Tools, newSpecs) {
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
	return l.agent.callModel(ctx, l.sessionID, l.steps, time.Now(), req)
}

func (l *loop) handleNoToolCalls(ctx context.Context) (bool, *RunResult, error) {
	steered := l.sq.drainOrClose()
	if len(steered) == 0 {
		return true, nil, nil
	}
	if err := l.applySteerMessages(ctx, steered); err != nil {
		out, ferr := l.finish(ctx, StopError, err)
		return true, out, ferr
	}
	return false, nil, nil
}

func (l *loop) handleToolCalls(ctx context.Context, toolMap map[string]Tool, calls []ToolCall, assistantMsgID string) (bool, *RunResult, error) {
	l.usageAcc.setParentUsage(l.totalUsage)
	resultBlocks, suspSig, dispatchErr := l.agent.dispatchTools(ctx, l.sessionID, l.steps, toolMap, calls, l.sq, l.usageAcc)
	l.totalUsage.Add(l.usageAcc.drainSubUsage())
	if suspSig != nil {
		out, err := l.persistSuspend(ctx, assistantMsgID, suspSig)
		return true, out, err
	}

	toolMsg := Message{
		ID:        uuid.NewString(),
		Role:      RoleTool,
		Blocks:    resultBlocks,
		CreatedAt: time.Now(),
	}
	if appendErr := l.appendRecord(ctx, Record{
		ID:        uuid.NewString(),
		Kind:      RecordMessage,
		Message:   &toolMsg,
		CreatedAt: time.Now(),
	}); appendErr != nil {
		out, ferr := l.finish(ctx, StopError, appendErr)
		return true, out, ferr
	}
	if dispatchErr != nil {
		out, ferr := l.finish(ctx, StopError, dispatchErr)
		return true, out, ferr
	}

	// Inject any mid-run interrupt steering messages at the tool boundary so the
	// model sees them on the very next step.
	if steered := l.sq.drainInterrupt(); len(steered) > 0 {
		if err := l.applySteerMessages(ctx, steered); err != nil {
			out, ferr := l.finish(ctx, StopError, err)
			return true, out, ferr
		}
		return false, nil, nil
	}

	if allFailed, sig := toolBatchErrorSignature(calls, resultBlocks); allFailed {
		l.consecutiveToolErrors++
		if sig == l.lastFailSig {
			l.repeatFailCount++
		} else {
			l.lastFailSig = sig
			l.repeatFailCount = 1
		}
		if stop, reason := l.agent.stopCondition.ShouldStop(ctx, l.stopState()); stop && reason == StopRepeatFail {
			l.agent.emit(ctx, Event{
				Type:      EventStatus,
				SessionID: l.sessionID,
				Step:      l.steps,
				Status:    fmt.Sprintf("stopped: repeated failing tool call (%d times)", l.repeatFailCount),
			})
			l.stopReason = StopRepeatFail
			return true, nil, nil
		}
	} else {
		l.resetErrorCounters()
	}
	return false, nil, nil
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
			Step:      l.steps,
			Status:    string(sm.Mode),
			Message:   &msg,
		})
		l.userRecID = recID
		l.currentInput = sm.Blocks
	}
	l.resetErrorCounters()
	return nil
}

func (l *loop) resetErrorCounters() {
	l.consecutiveToolErrors = 0
	l.lastFailSig = ""
	l.repeatFailCount = 0
}

func (l *loop) stopState() StopState {
	return StopState{
		Step:                  l.steps,
		TotalUsage:            l.totalUsage,
		Elapsed:               time.Since(l.started),
		ConsecutiveToolErrors: l.consecutiveToolErrors,
		RepeatFailCount:       l.repeatFailCount,
		Meta:                  l.meta,
	}
}

func (l *loop) recordUsage(u Usage) {
	if u.Total() == 0 {
		return
	}
	l.totalUsage.Add(u)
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

func (l *loop) maybeCompact(ctx context.Context, sysPrompt SystemPrompt, tools []ToolSpec, keepFrom string) error {
	return l.applyCompact(ctx, sysPrompt, tools, keepFrom, "")
}

func (l *loop) forceCompact(ctx context.Context, sysPrompt SystemPrompt, tools []ToolSpec, reason string) error {
	return l.applyCompact(ctx, sysPrompt, tools, l.userRecID, reason)
}

func (l *loop) applyCompact(ctx context.Context, sysPrompt SystemPrompt, tools []ToolSpec, keepFrom, forceReason string) error {
	req := compactRequest{
		store:     l.store,
		sessionID: l.sessionID,
		step:      l.steps,
		model:     l.model,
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
		step:      l.steps,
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
				Step:      l.steps,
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
		Step:       l.steps,
		Message:    finalMsg,
		Usage:      &l.totalUsage,
		StopReason: stopReason,
		DurationMs: time.Since(l.started).Milliseconds(),
	})

	res := &RunResult{
		RunID:           runIDFromContext(ctx),
		SessionID:       l.sessionID,
		Steps:           l.steps,
		TotalUsage:      l.totalUsage,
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

// synthesizeSubAgentFinal performs one tool-less wrap-up call so a sub-agent
// that hit MaxSteps still returns a distilled answer to its parent instead of
// an empty message.
func (l *loop) synthesizeSubAgentFinal(ctx context.Context) {
	l.steps++
	l.agent.emit(ctx, Event{Type: EventStepStart, SessionID: l.sessionID, Step: l.steps, Status: "thinking"})

	sysPrompt, err := l.composeSystemPrompt(ctx, nil)
	if err != nil {
		return
	}
	const wrapReminder = "<system-reminder>\nStep limit reached. Tools are now disabled. Synthesize and return the most complete, concise final answer you can based solely on the information already gathered.\n</system-reminder>"
	reminder := wrapReminder
	if trimmed := strings.TrimSpace(l.runReminder); trimmed != "" {
		reminder = "<system-reminder>\n" + trimmed + "\n\nStep limit reached. Tools are now disabled. Synthesize and return the most complete, concise final answer you can based solely on the information already gathered.\n</system-reminder>"
	}
	msgs, err := l.agent.historyView.Messages(ctx, l.records)
	if err != nil {
		return
	}
	msgs = appendEphemeralReminder(msgs, reminder)

	req := ModelRequest{
		SessionID:      l.sessionID,
		Model:          l.model,
		System:         sysPrompt,
		Messages:       msgs,
		Tools:          nil,
		Reasoning:      l.reasoning,
		MaxTokens:      l.agent.maxTokens,
		ResponseFormat: l.responseFormat,
		Meta:           l.meta,
	}
	stepStarted := time.Now()
	outcome, err := l.callModelWithOverflowFallback(ctx, stepStarted, req, reminder, nil, nil)
	if err != nil {
		return
	}
	l.lastUsage = outcome.Usage
	l.recordUsage(outcome.Usage)
	l.lastAssistant = outcome.Message
	_ = l.appendRecord(ctx, Record{
		ID:        uuid.NewString(),
		Kind:      RecordMessage,
		Message:   &outcome.Message,
		CreatedAt: time.Now(),
	})
	l.agent.emit(ctx, Event{
		Type:       EventStepEnd,
		SessionID:  l.sessionID,
		Step:       l.steps,
		Message:    &outcome.Message,
		Usage:      &outcome.Usage,
		DurationMs: time.Since(stepStarted).Milliseconds(),
		TTFTMs:     outcome.TTFTMs,
	})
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

func repeatFailWarningReminder(repeatFailCount, repeatFailLimit int) string {
	if repeatFailLimit >= 2 && repeatFailCount == repeatFailLimit-1 {
		return fmt.Sprintf("Failure repetition notice: the exact same failing tool call has failed %d consecutive times; repeating it once more will reach the repeat-fail limit (%d) and stop this run.", repeatFailCount, repeatFailLimit)
	}
	return ""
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
