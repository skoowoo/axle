package runtime

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// --- Before Loop ---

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

func (l *loop) restoreCheckpointProgress(cp *SuspendCheckpoint) {
	l.progress = LoopProgress{
		Steps:                 cp.Step,
		TotalUsage:            cp.TotalUsage,
		ConsecutiveToolErrors: cp.ConsecutiveToolErrors,
		RepeatFailCount:       cp.RepeatFailCount,
		LastFailSig:           cp.LastFailSig,
	}
}

// --- Phase: Plan & Policies ---

func (l *loop) runBeforeStepPolicies(ctx context.Context, plan *StepPlan) (StopReason, bool) {
	ctrl := l.loopControl(ctx)
	for _, p := range l.policies {
		if reason, stop := p.BeforeStep(ctx, l.snapshotForNextStep(plan.Mode), ctrl, plan); stop {
			return reason, true
		}
	}
	return "", false
}

func (l *loop) runAfterToolBatchPolicies(ctx context.Context, batch ToolBatchOutcome) (StopReason, bool) {
	ctrl := l.loopControl(ctx)
	snap := l.snapshotCurrent()
	for _, p := range l.policies {
		if reason, stop := p.AfterToolBatch(ctx, snap, ctrl, batch); stop {
			return reason, true
		}
	}
	return "", false
}

func (l *loop) runFinishCandidatePolicies(ctx context.Context) (bool, error) {
	ctrl := l.loopControl(ctx)
	snap := l.snapshotCurrent()
	for _, p := range l.policies {
		cont, err := p.OnFinishCandidate(ctx, snap, ctrl)
		if err != nil || cont {
			return cont, err
		}
	}
	return false, nil
}

func (l *loop) snapshotForNextStep(mode StepMode) LoopSnapshot {
	return LoopSnapshot{
		SessionID:              l.sessionID,
		Mode:                   mode,
		Step:                   l.progress.Steps + 1,
		Budgets:                l.agent.budgets,
		Elapsed:                time.Since(l.started),
		TotalUsage:             l.progress.TotalUsage,
		ConsecutiveToolErrors:  l.progress.ConsecutiveToolErrors,
		RepeatFailCount:        l.progress.RepeatFailCount,
		LastBatch:              l.progress.LastBatch,
		LastAssistant:          l.lastAssistant,
		Records:                l.records,
		SubAgent:               l.subScope != nil,
		SubAgentBudgetExceeded: l.subScope.isBudgetExceeded(),
		Meta:                   l.meta,
	}
}

func (l *loop) snapshotCurrent() LoopSnapshot {
	snap := l.snapshotForNextStep(StepModeNormal)
	snap.Step = l.progress.Steps
	return snap
}

func (l *loop) loopControl(ctx context.Context) LoopControl {
	return LoopControl{
		Progress: &l.progress,
		Emit:     func(ev Event) { l.agent.emit(ctx, ev) },
	}
}

// --- Phase: Call Model ---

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

func (l *loop) assembleStepContext(
	ctx context.Context,
	step int,
	specs *[]ToolSpec,
	toolMap *map[string]Tool,
	plan StepPlan,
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

	if !plan.SkipCompact {
		if err := l.maybeCompact(ctx, plan.Model, sysPrompt, *specs, l.userRecID); err != nil {
			return SystemPrompt{}, nil, "", err
		}
	}
	if !plan.DisableTools && len(l.records) > prevLen {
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

	msgs, err := l.agent.sessionEngine.Project(ctx, l.records)
	if err != nil {
		return SystemPrompt{}, nil, "", err
	}
	msgs = appendEphemeralReminder(msgs, reminder)
	return sysPrompt, msgs, reminder, nil
}

func (l *loop) composeSystemPrompt(ctx context.Context, tools []ToolSpec) (SystemPrompt, error) {
	return l.agent.promptComposer.Compose(ctx, PromptState{
		SessionID: l.sessionID,
		Tools:     tools,
		Meta:      l.meta,
	})
}

func (l *loop) buildStepReminder(ctx context.Context, step int, plan StepPlan) (string, error) {
	var parts []string
	if trimmed := strings.TrimSpace(l.runReminder); trimmed != "" {
		parts = append(parts, trimmed)
	}
	if !plan.SkipHostStepReminders && len(l.agent.stepReminders) > 0 {
		sState := ReminderState{
			SessionID: l.sessionID,
			Step:      step,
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
	parts = append(parts, plan.Reminders...)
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
	outcome, err := l.agent.callModel(ctx, l.sessionID, l.progress.Steps, stepStarted, req)
	if err == nil || !isContextOverflow(err) || len(l.records) == 0 {
		return outcome, err
	}

	// Reactive compaction fallback when the provider rejects the prompt as too long.
	prevLen := len(l.records)
	if cerr := l.forceCompact(ctx, req.Model, req.System, req.Tools, "context_overflow"); cerr != nil || len(l.records) <= prevLen {
		return outcome, err
	}
	if specs != nil {
		if newSpecs, newToolMap, rerr := l.resolveStepTools(ctx, l.progress.Steps); rerr == nil && !sameToolSpecNames(req.Tools, newSpecs) {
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
	newMsgs, perr := l.agent.sessionEngine.Project(ctx, l.records)
	if perr != nil {
		return outcome, err
	}
	req.Messages = appendEphemeralReminder(newMsgs, reminder)
	return l.agent.callModel(ctx, l.sessionID, l.progress.Steps, time.Now(), req)
}

// --- Phase: Run & Settle Tools ---

func (l *loop) toolDispatchRequest(ctx context.Context, step int, toolMap map[string]Tool, calls []ToolCall) ToolDispatchRequest {
	ap := l.agent.approver
	if runAp, ok := RunApproverFromContext(ctx); ok {
		ap = runAp
	}
	return ToolDispatchRequest{
		SessionID:      l.sessionID,
		Step:           step,
		Calls:          calls,
		Tools:          toolMap,
		MaxConcurrency: l.agent.budgets.MaxToolConcurrency,
		Timeout:        l.agent.toolTimeout,
		Permission:     l.agent.live.getPermission(),
		Approver:       ap,
		Interceptors:   l.agent.toolInterceptors,
		HasInterrupt:   l.sq.hasInterrupt,
		Emit:           func(ev Event) { l.agent.emit(ctx, ev) },
		AddSubUsage:    l.usageAcc.addSubUsage,
		BudgetExceeded: l.usageAcc.exceeded,
	}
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
			Step:      l.progress.Steps,
			Status:    string(sm.Mode),
			Message:   &msg,
		})
		l.userRecID = recID
		l.currentInput = sm.Blocks
	}
	l.progress.ResetErrorCounters()
	return nil
}

// --- Compaction ---

func (l *loop) maybeCompact(ctx context.Context, model string, sysPrompt SystemPrompt, tools []ToolSpec, keepFrom string) error {
	return l.applyCompact(ctx, model, sysPrompt, tools, keepFrom, "")
}

func (l *loop) forceCompact(ctx context.Context, model string, sysPrompt SystemPrompt, tools []ToolSpec, reason string) error {
	return l.applyCompact(ctx, model, sysPrompt, tools, l.userRecID, reason)
}

func (l *loop) applyCompact(ctx context.Context, model string, sysPrompt SystemPrompt, tools []ToolSpec, keepFrom, forceReason string) error {
	req := l.compactRequest(ctx, model, sysPrompt, tools, keepFrom)
	var (
		updated []Record
		cUsage  *Usage
		err     error
	)
	if forceReason != "" {
		updated, cUsage, err = l.agent.sessionEngine.ForceCompact(ctx, req, forceReason)
	} else {
		updated, cUsage, err = l.agent.sessionEngine.MaybeCompact(ctx, req)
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

func (l *loop) compactRequest(ctx context.Context, model string, sysPrompt SystemPrompt, tools []ToolSpec, keepFrom string) SessionCompactRequest {
	if model == "" {
		model = l.model
	}
	return SessionCompactRequest{
		Store:         l.store,
		SessionID:     l.sessionID,
		Step:          l.progress.Steps,
		Model:         model,
		ContextWindow: l.agent.ContextWindow(),
		MaxTokens:     l.agent.maxTokens,
		System:        sysPrompt,
		Tools:         tools,
		Records:       l.records,
		LastUsage:     l.lastUsage,
		Meta:          l.meta,
		KeepFrom:      keepFrom,
		Stream:        l.agent.compactionStreamFunc(l.sessionID, l.progress.Steps),
		Emit:          func(ev Event) { l.agent.emit(ctx, ev) },
		AcquireLock:   l.agent.locks.acquire,
	}
}

func (l *loop) maybeScheduleAsyncCompact(ctx context.Context) {
	ac, ok := l.agent.sessionEngine.(AsyncCompactor)
	if !ok {
		return
	}
	req := l.compactRequest(ctx, l.model, l.lastSysPrompt, l.lastTools, "")
	ac.ScheduleAsync(ctx, req)
}

// --- After Loop ---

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
				Step:      l.progress.Steps,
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
		Step:       l.progress.Steps,
		Message:    finalMsg,
		Usage:      &l.progress.TotalUsage,
		StopReason: stopReason,
		DurationMs: time.Since(l.started).Milliseconds(),
	})

	res := &RunResult{
		RunID:           runIDFromContext(ctx),
		SessionID:       l.sessionID,
		Steps:           l.progress.Steps,
		TotalUsage:      l.progress.TotalUsage,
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

// --- Loop State & Pure Helpers ---

func (l *loop) recordUsage(u Usage) {
	if u.Total() == 0 {
		return
	}
	l.progress.TotalUsage.Add(u)
	l.subScope.addUsage(u)
}

func (l *loop) appendRecord(ctx context.Context, rec Record) error {
	updated, err := AppendRecord(ctx, l.store, l.sessionID, l.records, rec)
	if err != nil {
		return err
	}
	l.records = updated
	return nil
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

func wrapSystemReminder(parts []string) string {
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	return "<system-reminder>\n" + strings.Join(cleaned, "\n\n") + "\n</system-reminder>"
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
	for k, v := range src {
		out[k] = v
	}
	return out
}
