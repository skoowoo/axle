package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Run executes the core agent loop:
// Session -> Context/Compact -> Model Stream -> Tool Dispatch (concurrent read-only, sequential write) -> Repeat.
func (e *Agent) Run(ctx context.Context, in RunInput) (runRes *RunResult, runErr error) {
	started := time.Now()
	model := e.model
	if in.Model != "" && in.Model != "default" {
		model = in.Model
	}
	reasoning := e.reasoning
	if in.Reasoning != "" && in.Reasoning != ReasoningDefault {
		reasoning = in.Reasoning
	}
	runInstr := strings.TrimSpace(in.Instructions)
	meta := map[string]any{}
	maps.Copy(meta, in.Meta)

	store := e.sessions
	if in.NoPersist {
		store = newMemorySessionStore()
	}

	var unlock func()
	if !in.NoPersist && in.SessionID != "" {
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
	if !in.NoPersist && unlock == nil {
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

	var totalUsage Usage

	prePrompt, err := e.promptComposer.Compose(ctx, PromptState{
		Cwd:              e.cwd,
		ExtraAllowedDirs: e.extraDirs,
		PermissionMode:   e.permissionMode,
		Instructions:     e.instructions,
		ProjectContext:   projectCtx,
		Skills:           runSkills,
		Meta:             meta,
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

	e.emit(Event{Type: EventRunStart, SessionID: sessionID, Status: "working", Meta: meta})
	sq := e.registerActiveRun(sessionID)
	defer e.unregisterActiveRun(sessionID, sq)

	return e.runLoop(ctx, loopState{
		started:        started,
		store:          store,
		sessionID:      sessionID,
		model:          model,
		reasoning:      reasoning,
		runInstr:       runInstr,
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
	runInstr       string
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
	runInstr := st.runInstr
	projectCtx := st.projectCtx
	runSkills := st.runSkills
	meta := st.meta
	records := st.records
	userRecID := st.userRecID
	currentInput := st.currentInput
	totalUsage := st.totalUsage
	sq := st.sq

	var lastUsage Usage
	var lastAssistant Message
	stopReason := "end_turn"
	steps := 0
	consecutiveToolErrors := 0
	lastFailSig := ""
	repeatFailCount := 0

	for {
		if err := ctx.Err(); err != nil {
			stopReason = "cancelled"
			e.emit(Event{Type: EventRunEnd, SessionID: sessionID, StopReason: stopReason, DurationMs: time.Since(started).Milliseconds()})
			return &RunResult{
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
		e.emit(Event{Type: EventStepStart, SessionID: sessionID, Step: steps, Status: "thinking"})

		var recallTool Tool
		if HasCompactedOrPrunedHistory(records) {
			recallTool = e.buildRecallTool(store, sessionID)
		}
		tools, err := e.resolveTools(ctx, steps, meta, len(runSkills) > 0, recallTool)
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		specs := make([]ToolSpec, 0, len(tools))
		toolMap := make(map[string]Tool, len(tools))
		for _, t := range tools {
			sp := t.Spec()
			specs = append(specs, sp)
			toolMap[sp.Name] = t
		}

		sysPrompt, msgs, reminder, updatedRecs, cUsage, err := e.prepareContext(ctx, store, sessionID, steps, model, runInstr, projectCtx, runSkills, currentInput, records, lastUsage, specs, meta, userRecID)
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		records = updatedRecs
		if cUsage != nil {
			totalUsage.Add(*cUsage)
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
		assistantMsg, stepUsage, sr, err := e.callModel(ctx, sessionID, steps, stepStarted, req)
		if err != nil && isContextOverflow(err) && e.compactor != nil {
			// Reactive compaction fallback when the provider rejects the prompt as too long.
			compactedRecs, rcUsage, cerr := e.forceCompact(ctx, store, sessionID, steps, model, sysPrompt, specs, records, lastUsage, meta, userRecID, "context_overflow")
			if cerr == nil && len(compactedRecs) > len(records) {
				records = compactedRecs
				if rcUsage != nil {
					totalUsage.Add(*rcUsage)
				}
				if newMsgs, perr := e.historyView.Project(ctx, records); perr == nil {
					req.Messages = appendEphemeralReminder(newMsgs, reminder)
					stepStarted = time.Now()
					assistantMsg, stepUsage, sr, err = e.callModel(ctx, sessionID, steps, stepStarted, req)
				}
			}
		}
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		lastUsage = stepUsage
		totalUsage.Add(stepUsage)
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
			return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}
		e.emit(Event{
			Type:      EventStepEnd,
			SessionID: sessionID,
			Step:      steps,
			Message:   &assistantMsg,
			Usage:     &stepUsage,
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
					return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
				}
				currentInput = sm.Blocks
			}
			consecutiveToolErrors = 0
			lastFailSig = ""
			repeatFailCount = 0
			continue
		}

		resultBlocks, suspSig, err := e.dispatchTools(ctx, sessionID, steps, toolMap, calls, sq)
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
				Instructions:   runInstr,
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
			return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, appendErr)
		}
		records = updated
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
		}

		// Inject any mid-run interrupt steering messages at the tool boundary so the
		// model sees them on the very next step.
		if steered := sq.drainInterrupt(); len(steered) > 0 {
			for _, sm := range steered {
				records, userRecID, err = e.appendSteerMessage(ctx, store, sessionID, steps, records, sm)
				if err != nil {
					return e.failRun(sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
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
				stopReason = "doom_loop"
				e.emit(Event{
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

	e.emit(Event{
		Type:       EventRunEnd,
		SessionID:  sessionID,
		Step:       steps,
		Usage:      &totalUsage,
		StopReason: stopReason,
		DurationMs: time.Since(started).Milliseconds(),
	})

	return &RunResult{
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
	model, runInstr string,
	projectCtx string,
	skills []SkillMeta,
	inputBlocks []ContentBlock,
	records []Record,
	lastUsage Usage,
	tools []ToolSpec,
	meta map[string]any,
	keepFrom string,
) (SystemPrompt, []Message, string, []Record, *Usage, error) {
	sysPrompt, err := e.promptComposer.Compose(ctx, PromptState{
		Cwd:              e.cwd,
		ExtraAllowedDirs: e.extraDirs,
		PermissionMode:   e.permissionMode,
		Instructions:     e.instructions,
		ProjectContext:   projectCtx,
		Skills:           skills,
		Tools:            tools,
		Meta:             meta,
	})
	if err != nil {
		return SystemPrompt{}, nil, "", records, nil, err
	}

	var reminderParts []string
	if trimmed := strings.TrimSpace(runInstr); trimmed != "" {
		reminderParts = append(reminderParts, trimmed)
	}
	if len(e.contextProviders) > 0 {
		cState := ContextState{
			SessionID: sessionID,
			Step:      step,
			Cwd:       e.cwd,
			Input:     inputBlocks,
			Records:   records,
			Meta:      meta,
		}
		for _, cp := range e.contextProviders {
			chunk, cerr := cp.Provide(ctx, cState)
			if cerr != nil {
				return SystemPrompt{}, nil, "", records, nil, cerr
			}
			if trimmed := strings.TrimSpace(chunk); trimmed != "" {
				reminderParts = append(reminderParts, trimmed)
			}
		}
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

func (e *Agent) maybeCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	model string,
	sysPrompt SystemPrompt,
	tools []ToolSpec,
	records []Record,
	lastUsage Usage,
	meta map[string]any,
	keepFrom string,
) ([]Record, *Usage, error) {
	if e.compactTrigger == nil && e.compactor == nil {
		return records, nil, nil
	}

	eff := EffectiveRecords(records)
	if len(eff) == 0 {
		return records, nil, nil
	}

	// L1: Zero-cost micro-compaction (prune older large tool outputs before invoking LLM).
	if cw := e.ContextWindow(); cw > 0 {
		msgs, perr := e.historyView.Project(ctx, records)
		if perr == nil {
			est := e.tokenEstimator.Estimate(sysPrompt, msgs, lastUsage)
			if lastUsage.PromptTokens() == 0 && len(tools) > 0 {
				est += estimateToolsTokens(tools)
			}
			if est >= int(float64(cw)*DefaultPruneSoftRatio) {
				if cutoff := selectPruneCutoff(eff, keepFrom); cutoff != "" {
					if pruned, aerr := appendRecord(ctx, store, sessionID, records, Record{
						ID:        uuid.NewString(),
						Kind:      RecordPrune,
						PruneUpTo: cutoff,
						CreatedAt: time.Now(),
					}); aerr == nil {
						records = pruned
						eff = EffectiveRecords(records)
						// Re-estimate with pruned projection; lastUsage is now stale.
						lastUsage = Usage{}
					}
				}
			}
		}
	}

	if e.compactTrigger == nil || e.compactor == nil {
		return records, nil, nil
	}

	effectiveKeepFrom := selectCompactTail(eff, keepFrom, e.ContextWindow())
	prefix := recordsBefore(eff, effectiveKeepFrom)
	if len(prefix) == 0 {
		return records, nil, nil
	}
	msgs, err := e.historyView.Project(ctx, records)
	if err != nil {
		return records, nil, err
	}
	est := e.tokenEstimator.Estimate(sysPrompt, msgs, lastUsage)
	if lastUsage.PromptTokens() == 0 && len(tools) > 0 {
		est += estimateToolsTokens(tools)
	}
	cState := CompactState{
		SessionID:             sessionID,
		Model:                 model,
		ContextWindow:         e.ContextWindow(),
		EstimatedTokens:       est,
		LastUsage:             lastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(eff),
		Meta:                  meta,
	}
	ok, reason := e.compactTrigger.ShouldCompact(ctx, cState)
	if !ok {
		return records, nil, nil
	}
	return e.runCompact(ctx, store, sessionID, step, records, cState, effectiveKeepFrom, reason)
}

func (e *Agent) forceCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	model string,
	sysPrompt SystemPrompt,
	tools []ToolSpec,
	records []Record,
	lastUsage Usage,
	meta map[string]any,
	keepFrom string,
	reason string,
) ([]Record, *Usage, error) {
	if e.compactor == nil {
		return records, nil, nil
	}
	eff := EffectiveRecords(records)
	effectiveKeepFrom := selectCompactTail(eff, keepFrom, e.ContextWindow())
	prefix := recordsBefore(eff, effectiveKeepFrom)
	if len(prefix) == 0 {
		// Nothing before tail; compact everything up to the current records.
		prefix = eff
		effectiveKeepFrom = ""
	}
	if len(prefix) == 0 {
		return records, nil, nil
	}
	msgs, err := e.historyView.Project(ctx, records)
	if err != nil {
		return records, nil, err
	}
	est := e.tokenEstimator.Estimate(sysPrompt, msgs, lastUsage)
	if lastUsage.PromptTokens() == 0 && len(tools) > 0 {
		est += estimateToolsTokens(tools)
	}
	cState := CompactState{
		SessionID:             sessionID,
		Model:                 model,
		ContextWindow:         e.ContextWindow(),
		EstimatedTokens:       est,
		LastUsage:             lastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(eff),
		Meta:                  meta,
	}
	return e.runCompact(ctx, store, sessionID, step, records, cState, effectiveKeepFrom, reason)
}

func (e *Agent) runCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	records []Record,
	cState CompactState,
	keepFrom string,
	reason string,
) ([]Record, *Usage, error) {
	e.emit(Event{Type: EventCompactStart, SessionID: sessionID, Step: step, Status: reason})
	out, cerr := e.compactor.Compact(ctx, cState)
	if cerr != nil {
		e.emit(Event{Type: EventError, SessionID: sessionID, Step: step, Error: "compact failed: " + cerr.Error()})
		e.emit(Event{Type: EventCompactEnd, SessionID: sessionID, Step: step})
		return records, nil, nil
	}
	if out.Usage != nil && out.Usage.Total() > 0 {
		u := *out.Usage
		e.emit(Event{Type: EventUsage, SessionID: sessionID, Step: step, Usage: &u})
	}
	if strings.TrimSpace(out.Summary) == "" {
		e.emit(Event{Type: EventCompactEnd, SessionID: sessionID, Step: step})
		return records, out.Usage, nil
	}
	records, err := appendRecord(ctx, store, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordCompact,
		Summary:   out.Summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	})
	e.emit(Event{Type: EventCompactEnd, SessionID: sessionID, Step: step})
	return records, out.Usage, err
}

func (e *Agent) Compact(ctx context.Context, sessionID, model string) (string, error) {
	store := e.sessions
	if sessionID == "" {
		return "", errors.New("axle: session id is required")
	}
	unlock, err := e.lockSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	defer unlock()

	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if e.compactor == nil {
		return "", errors.New("axle: compactor is not configured")
	}
	eff := EffectiveRecords(records)
	keepFrom := selectCompactTail(eff, "", e.ContextWindow())
	prefix := recordsBefore(eff, keepFrom)
	if len(prefix) == 0 {
		prefix = eff
		keepFrom = ""
	}
	out, err := e.compactor.Compact(ctx, CompactState{
		SessionID:     sessionID,
		Model:         model,
		ContextWindow: e.ContextWindow(),
		Records:       prefix,
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out.Summary) == "" {
		return "", errors.New("axle: compactor returned empty summary")
	}
	_, err = appendRecord(ctx, store, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordCompact,
		Summary:   out.Summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	})
	return out.Summary, err
}

// selectPruneCutoff returns the newest RoleTool record ID outside the protected live tail
// that contains an unpruned large tool output, or "" if nothing new can be pruned.
func selectPruneCutoff(eff []Record, keepFrom string) string {
	lastCompactIdx := -1
	lastPruneIdx := -1
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].Kind == RecordCompact && lastCompactIdx < 0 {
			lastCompactIdx = i
		}
		if eff[i].Kind == RecordPrune && lastPruneIdx < 0 && eff[i].PruneUpTo != "" {
			for j := i - 1; j >= 0; j-- {
				if eff[j].ID == eff[i].PruneUpTo {
					lastPruneIdx = j
					break
				}
			}
		}
	}

	// Protect the most recent 2 tool results (and anything from keepFrom onwards).
	protectedIdx := len(eff)
	if keepFrom != "" {
		for i := len(eff) - 1; i >= 0; i-- {
			if eff[i].ID == keepFrom {
				protectedIdx = i
				break
			}
		}
	}
	toolSeen := 0
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].Kind == RecordMessage && eff[i].Message != nil && eff[i].Message.Role == RoleTool {
			toolSeen++
			if toolSeen == 2 && i < protectedIdx {
				protectedIdx = i
				break
			}
		}
	}

	cutoff := ""
	for i := max(lastCompactIdx+1, lastPruneIdx+1); i < protectedIdx; i++ {
		r := eff[i]
		if r.Kind != RecordMessage || r.Message == nil || r.Message.Role != RoleTool {
			continue
		}
		for _, b := range r.Message.Blocks {
			if b.Type == BlockToolResult && b.ToolResult != nil {
				if len(b.ToolResult.TextContent()) >= DefaultPruneMinChars || b.ToolResult.HasImages() {
					cutoff = r.ID
					break
				}
			}
		}
	}
	return cutoff
}

// selectCompactTail picks a RoleUser boundary for KeepFrom so recent turns stay verbatim
// after compaction (~15% of contextWindow, aligned to clean user turn boundaries).
func selectCompactTail(eff []Record, explicitKeepFrom string, contextWindow int) string {
	if explicitKeepFrom != "" {
		return explicitKeepFrom
	}
	active := ActiveWindowRecords(eff)
	var userIndices []int
	for i, r := range active {
		if r.Kind == RecordMessage && r.Message != nil && r.Message.Role == RoleUser {
			userIndices = append(userIndices, i)
		}
	}
	// Keep at least 1 older turn to summarize; if <= 2 user turns, compact all of them.
	if len(userIndices) <= 2 {
		return ""
	}
	budget := contextWindow / 6
	if budget <= 0 {
		budget = 16_000
	}
	// Walk backwards over user turns while remaining within tail token budget.
	chosen := userIndices[len(userIndices)-1]
	tokens := 0
	for ui := len(userIndices) - 1; ui >= 1; ui-- {
		from := userIndices[ui]
		to := len(active)
		if ui+1 < len(userIndices) {
			to = userIndices[ui+1]
		}
		turnTokens := 0
		for j := from; j < to; j++ {
			if active[j].Kind == RecordMessage && active[j].Message != nil {
				turnTokens += DefaultTokenEstimator(SystemPrompt{}, []Message{*active[j].Message}, Usage{})
			}
		}
		if tokens+turnTokens > budget && ui < len(userIndices)-1 {
			break
		}
		tokens += turnTokens
		chosen = from
	}
	return active[chosen].ID
}

func recordsBefore(records []Record, keepFrom string) []Record {
	if keepFrom == "" {
		return records
	}
	for i, r := range records {
		if r.ID == keepFrom {
			return records[:i]
		}
	}
	return records
}

func isContextOverflow(err error) bool {
	var ov interface{ IsContextOverflow() bool }
	return errors.As(err, &ov) && ov.IsContextOverflow()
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

func (e *Agent) callModel(ctx context.Context, sessionID string, step int, stepStarted time.Time, req ModelRequest) (Message, Usage, string, error) {
	streamFn := StreamFunc(e.provider.Stream)
	for i := len(e.modelInterceptors) - 1; i >= 0; i-- {
		streamFn = e.modelInterceptors[i](streamFn)
	}

	sigProvider := resolveProviderID(e.provider.ID(), req.Model)

	for attempt := 0; ; attempt++ {
		stream, err := streamFn(ctx, req)
		if err != nil {
			if !e.waitRetry(ctx, attempt, err) {
				return Message{}, Usage{}, "", err
			}
			continue
		}

		msg, usage, stopReason, emittedAny, serr := e.consumeStream(stream, sessionID, step, stepStarted, req.Model, sigProvider)
		_ = stream.Close()
		if serr == nil {
			return msg, usage, stopReason, nil
		}
		// Only retry mid-stream failures if nothing was emitted to the caller yet.
		if !emittedAny && e.waitRetry(ctx, attempt, serr) {
			continue
		}
		return Message{}, usage, "", serr
	}
}

func (e *Agent) waitRetry(ctx context.Context, attempt int, err error) bool {
	if e.retry == nil || ctx.Err() != nil {
		return false
	}
	dec := e.retry.Decide(attempt, err)
	if !dec.Retry {
		return false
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

func (e *Agent) consumeStream(stream ModelStream, sessionID string, step int, stepStarted time.Time, model, sigProvider string) (Message, Usage, string, bool, error) {
	var textBuf, thoughtBuf strings.Builder
	var thoughtSig string
	var calls []ToolCall
	var usage Usage
	var stopReason string
	firstText := false
	emittedAny := false

	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Message{}, usage, "", emittedAny, err
		}
		switch ev.Type {
		case ModelEventTextDelta:
			if ev.Delta != "" {
				emittedAny = true
				if !firstText {
					firstText = true
					e.emit(Event{Type: EventStatus, SessionID: sessionID, Step: step, Status: "streaming", TTFTMs: time.Since(stepStarted).Milliseconds()})
				}
				textBuf.WriteString(ev.Delta)
				e.emit(Event{Type: EventTextDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case ModelEventThoughtDelta:
			if ev.Delta != "" {
				emittedAny = true
				thoughtBuf.WriteString(ev.Delta)
				e.emit(Event{Type: EventThoughtDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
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
				stopReason = ev.StopReason
			}
		}
	}

	if usage.Total() > 0 {
		e.emit(Event{Type: EventUsage, SessionID: sessionID, Step: step, Usage: &usage, DurationMs: time.Since(stepStarted).Milliseconds()})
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
	return msg, usage, stopReason, emittedAny, nil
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
	e.emit(Event{
		Type:      EventSteer,
		SessionID: sessionID,
		Step:      step,
		Status:    string(sm.Mode),
		Message:   &msg,
	})
	return updated, recID, nil
}

// dispatchTools runs all-read-only batches concurrently (bounded by maxToolConcurrency)
// while keeping mutating batches sequential. If a tool or approver triggers Suspend,
// dispatchTools returns a non-nil *toolSuspendSignal capturing already-completed results
// and remaining unstarted calls so Agent.Resume can continue cleanly.
func (e *Agent) dispatchTools(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, calls []ToolCall, sq *steerQueue) ([]ContentBlock, *toolSuspendSignal, error) {
	results := make([]ToolResult, len(calls))
	errs := make([]error, len(calls))
	order := make([]string, len(calls))
	for i, c := range calls {
		order[i] = c.ID
	}

	allReadOnly := len(calls) > 1
	if allReadOnly {
		for _, c := range calls {
			t, ok := toolMap[c.Name]
			if !ok || !t.Spec().ReadOnly {
				allReadOnly = false
				break
			}
		}
	}

	if allReadOnly {
		limit := e.maxToolConcurrency
		if limit <= 0 {
			limit = DefaultMaxToolConcurrency
		}
		sem := make(chan struct{}, limit)
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func(idx int, c ToolCall) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
					if sq.hasInterrupt() {
						results[idx] = ToolResult{
							ToolCallID: c.ID,
							Name:       c.Name,
							Content:    "skipped: superseded by user steering message",
						}
						return
					}
					results[idx], errs[idx] = e.executeTool(ctx, sessionID, step, toolMap, c)
				case <-ctx.Done():
					results[idx] = ToolResult{
						ToolCallID: c.ID,
						Name:       c.Name,
						Content:    ctx.Err().Error(),
						IsError:    true,
					}
					errs[idx] = ctx.Err()
				}
			}(i, call)
		}
		wg.Wait()

		// Check if any concurrent read-only tool suspended.
		firstSuspIdx := -1
		var firstSusp *internalSuspend
		for i, err := range errs {
			if err == nil {
				continue
			}
			var isusp *internalSuspend
			if errors.As(err, &isusp) {
				if firstSuspIdx == -1 {
					firstSuspIdx = i
					firstSusp = isusp
				}
			} else {
				// Non-suspend fatal error takes precedence.
				blocks := make([]ContentBlock, len(results))
				for k := range results {
					r := results[k]
					blocks[k] = ContentBlock{Type: BlockToolResult, ToolResult: &r}
				}
				return blocks, nil, err
			}
		}
		if firstSuspIdx >= 0 {
			var completed []ToolResult
			var remaining []ToolCall
			for i := range calls {
				if i == firstSuspIdx {
					continue
				}
				if errs[i] == nil {
					completed = append(completed, results[i])
				} else {
					remaining = append(remaining, calls[i])
				}
			}
			return nil, &toolSuspendSignal{
				Kind:          firstSusp.Kind,
				Call:          calls[firstSuspIdx],
				Err:           firstSusp.Err,
				Completed:     completed,
				Remaining:     remaining,
				OriginalOrder: order,
			}, nil
		}
	} else {
		for i, call := range calls {
			if sq.hasInterrupt() {
				for j := i; j < len(calls); j++ {
					results[j] = ToolResult{
						ToolCallID: calls[j].ID,
						Name:       calls[j].Name,
						Content:    "skipped: superseded by user steering message",
					}
				}
				break
			}
			if err := ctx.Err(); err != nil {
				results[i] = ToolResult{
					ToolCallID: call.ID,
					Name:       call.Name,
					Content:    err.Error(),
					IsError:    true,
				}
				errs[i] = err
				continue
			}
			results[i], errs[i] = e.executeTool(ctx, sessionID, step, toolMap, call)
			if errs[i] != nil {
				var isusp *internalSuspend
				if errors.As(errs[i], &isusp) {
					completed := append([]ToolResult(nil), results[:i]...)
					remaining := append([]ToolCall(nil), calls[i+1:]...)
					return nil, &toolSuspendSignal{
						Kind:          isusp.Kind,
						Call:          call,
						Err:           isusp.Err,
						Completed:     completed,
						Remaining:     remaining,
						OriginalOrder: order,
					}, nil
				}
				// Stop running remaining mutating tools after a fatal error (e.g. approver rejection error),
				// but synthesize paired tool_result entries so session history remains valid.
				for j := i + 1; j < len(calls); j++ {
					results[j] = ToolResult{
						ToolCallID: calls[j].ID,
						Name:       calls[j].Name,
						Content:    "skipped: earlier tool call aborted",
						IsError:    true,
					}
				}
				break
			}
		}
	}

	blocks := make([]ContentBlock, len(results))
	for i := range results {
		r := results[i]
		blocks[i] = ContentBlock{Type: BlockToolResult, ToolResult: &r}
	}
	for _, err := range errs {
		if err != nil {
			return blocks, nil, err
		}
	}
	return blocks, nil, nil
}

func (e *Agent) executeTool(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall) (ToolResult, error) {
	started := time.Now()
	t, ok := toolMap[call.Name]
	if !ok {
		e.emit(Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}

	spec := t.Spec()
	if len(spec.Meta) > 0 || spec.ReadOnly {
		merged := make(map[string]any, len(spec.Meta)+len(call.Meta)+1)
		maps.Copy(merged, spec.Meta)
		if spec.ReadOnly {
			merged["readOnly"] = true
		}
		maps.Copy(merged, call.Meta)
		call.Meta = merged
	}
	e.emit(Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})

	e.mu.RLock()
	gk, ap := e.permission, e.approver
	e.mu.RUnlock()
	verdict, err := gk.Evaluate(ctx, call, spec)
	if err != nil {
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "permission error: " + err.Error(), IsError: true}), nil
	}
	switch verdict.Decision {
	case PermissionDeny:
		msg := verdict.Reason
		if msg == "" {
			msg = "tool call denied by policy"
		}
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
	case PermissionAsk:
		ok, aerr := ap.Approve(ctx, call, verdict.Reason)
		if aerr != nil {
			if se, isSusp := AsSuspendError(aerr); isSusp {
				return ToolResult{}, &internalSuspend{Kind: SuspendKindApproval, Err: se}
			}
			if rej, isRej := AsUserRejectionError(aerr); isRej {
				return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: rej.Error(), IsError: true}), nil
			}
			return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: aerr.Error(), IsError: true}), aerr
		}
		if !ok {
			return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "tool call rejected by user", IsError: true}), nil
		}
	}

	return e.executeToolBody(ctx, sessionID, step, started, t, call)
}

func (e *Agent) executeToolApproved(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall) (ToolResult, error) {
	started := time.Now()
	e.emit(Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})

	t, ok := toolMap[call.Name]
	if !ok {
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}
	return e.executeToolBody(ctx, sessionID, step, started, t, call)
}

func (e *Agent) executeToolBody(ctx context.Context, sessionID string, step int, started time.Time, t Tool, call ToolCall) (ToolResult, error) {
	execFn := ToolExecFunc(t.Execute)
	for i := len(e.toolInterceptors) - 1; i >= 0; i-- {
		execFn = e.toolInterceptors[i](execFn)
	}

	toolCtx := ctx
	var cancel context.CancelFunc
	if e.toolTimeout > 0 {
		toolCtx, cancel = context.WithTimeout(ctx, e.toolTimeout)
		defer cancel()
	}

	res, err := invokeToolSafely(toolCtx, execFn, call)
	if err != nil {
		if se, isSusp := AsSuspendError(err); isSusp {
			return ToolResult{}, &internalSuspend{Kind: SuspendKindTool, Err: se}
		}
		res = ToolResult{ToolCallID: call.ID, Name: call.Name, Content: err.Error(), IsError: true}
	}
	if res.ToolCallID == "" {
		res.ToolCallID = call.ID
	}
	if res.Name == "" {
		res.Name = call.Name
	}
	if e.truncator != nil {
		if res.Content != "" {
			res.Content = e.truncator.Truncate(call.Name, res.Content)
		}
		for i := range res.Blocks {
			if res.Blocks[i].Type == BlockText && res.Blocks[i].Text != "" {
				res.Blocks[i].Text = e.truncator.Truncate(call.Name, res.Blocks[i].Text)
			}
		}
	}
	return e.finishTool(sessionID, step, started, res), nil
}

func invokeToolSafely(ctx context.Context, fn ToolExecFunc, call ToolCall) (res ToolResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool %s panicked: %v", call.Name, r)
		}
	}()
	return fn(ctx, call)
}

func toolBatchErrorSignature(calls []ToolCall, blocks []ContentBlock) (bool, string) {
	if len(blocks) == 0 {
		return false, ""
	}
	var parts []string
	for i, b := range blocks {
		if b.ToolResult == nil || !b.ToolResult.IsError {
			return false, ""
		}
		var input string
		if i < len(calls) {
			input = strings.TrimSpace(string(calls[i].Input))
		}
		errMsg := b.ToolResult.TextContent()
		if len(errMsg) > 200 {
			errMsg = errMsg[:200]
		}
		parts = append(parts, b.ToolResult.Name+"|"+input+"|"+errMsg)
	}
	return true, strings.Join(parts, "\n")
}

func (e *Agent) finishTool(sessionID string, step int, started time.Time, res ToolResult) ToolResult {
	e.emit(Event{
		Type:       EventToolEnd,
		SessionID:  sessionID,
		Step:       step,
		ToolResult: &res,
		DurationMs: time.Since(started).Milliseconds(),
	})
	return res
}

func (e *Agent) failRun(sessionID string, steps int, totalUsage Usage, lastInput int, started time.Time, err error) (*RunResult, error) {
	e.emit(Event{Type: EventError, SessionID: sessionID, Step: steps, Error: err.Error()})
	e.emit(Event{Type: EventRunEnd, SessionID: sessionID, Step: steps, Usage: &totalUsage, StopReason: "error", DurationMs: time.Since(started).Milliseconds()})
	return &RunResult{
		SessionID:       sessionID,
		Steps:           steps,
		TotalUsage:      totalUsage,
		LastInputTokens: lastInput,
		ContextWindow:   e.ContextWindow(),
		StopReason:      "error",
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

func stepsSinceCompact(records []Record) int {
	n := 0
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordCompact {
			break
		}
		if records[i].Kind == RecordMessage && records[i].Message != nil && records[i].Message.Role == RoleAssistant {
			n++
		}
	}
	return n
}
