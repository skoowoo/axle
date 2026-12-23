package agent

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
func (e *Agent) Run(ctx context.Context, in RunInput) (*RunResult, error) {
	started := time.Now()
	model := e.model
	if in.Model != "" && in.Model != "default" {
		model = in.Model
	}
	reasoning := e.reasoning
	if in.Reasoning != "" && in.Reasoning != ReasoningDefault {
		reasoning = in.Reasoning
	}
	hostInstr := e.hostInstructions
	if in.HostInstructions != "" {
		hostInstr = in.HostInstructions
	}
	replaceBase := e.replaceBase
	if in.ReplaceBase != nil {
		replaceBase = *in.ReplaceBase
	}
	meta := map[string]any{}
	maps.Copy(meta, in.Meta)

	store := e.sessions
	if in.NoPersist {
		store = newMemorySessionStore()
	}
	sessionID, err := store.OpenOrCreate(ctx, in.SessionID, SessionMeta{
		Cwd:   e.cwd,
		Model: model,
		Meta:  meta,
	})
	if err != nil {
		return nil, err
	}

	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	records, err = e.maybeCompact(ctx, store, sessionID, 0, model, records, Usage{}, meta, "")
	if err != nil {
		return nil, err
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

	var totalUsage Usage
	var lastUsage Usage
	var lastAssistant Message
	stopReason := "end_turn"
	steps := 0

	for {
		if err := ctx.Err(); err != nil {
			stopReason = "cancelled"
			e.emit(Event{Type: EventRunEnd, SessionID: sessionID, StopReason: stopReason, DurationMs: time.Since(started).Milliseconds()})
			return &RunResult{
				SessionID:       sessionID,
				Message:         lastAssistant,
				Steps:           steps,
				TotalUsage:      totalUsage,
				LastInputTokens: lastUsage.InputTokens,
				ContextWindow:   e.ContextWindow(),
				StopReason:      stopReason,
				Duration:        time.Since(started),
			}, err
		}

		if stop, reason := e.stopCondition.ShouldStop(ctx, StopState{
			Step:       steps,
			TotalUsage: totalUsage,
			Elapsed:    time.Since(started),
			Meta:       meta,
		}); stop {
			stopReason = reason
			break
		}
		steps++
		e.emit(Event{Type: EventStepStart, SessionID: sessionID, Step: steps, Status: "thinking"})

		tools, err := e.resolveTools(ctx, steps, meta)
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.InputTokens, started, err)
		}
		specs := make([]ToolSpec, 0, len(tools))
		toolMap := make(map[string]Tool, len(tools))
		for _, t := range tools {
			sp := t.Spec()
			specs = append(specs, sp)
			toolMap[sp.Name] = t
		}

		sysPrompt, msgs, updatedRecs, err := e.prepareContext(ctx, store, sessionID, steps, model, hostInstr, replaceBase, records, lastUsage, specs, meta, userRecID)
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.InputTokens, started, err)
		}
		records = updatedRecs

		req := ModelRequest{
			Model:     model,
			System:    sysPrompt,
			Messages:  msgs,
			Tools:     specs,
			Reasoning: reasoning,
			MaxTokens: e.maxTokens,
			Meta:      meta,
		}

		stepStarted := time.Now()
		assistantMsg, stepUsage, sr, err := e.callModel(ctx, sessionID, steps, stepStarted, req)
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.InputTokens, started, err)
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
			return e.failRun(sessionID, steps, totalUsage, lastUsage.InputTokens, started, err)
		}

		calls := assistantMsg.ToolCalls()
		if len(calls) == 0 {
			break
		}

		resultBlocks, err := e.dispatchTools(ctx, sessionID, steps, toolMap, calls)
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
			return e.failRun(sessionID, steps, totalUsage, lastUsage.InputTokens, started, appendErr)
		}
		records = updated
		if err != nil {
			return e.failRun(sessionID, steps, totalUsage, lastUsage.InputTokens, started, err)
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
		LastInputTokens: lastUsage.InputTokens,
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
	model, hostInstr string,
	replaceBase bool,
	records []Record,
	lastUsage Usage,
	tools []ToolSpec,
	meta map[string]any,
	keepFrom string,
) (SystemPrompt, []Message, []Record, error) {
	skills := e.collectSkills(ctx)
	var projectCtx string
	if e.projectContext != nil {
		projectCtx = e.projectContext.Load(ctx, e.cwd)
	}
	sysPrompt, err := e.promptComposer.Compose(ctx, PromptState{
		Cwd:              e.cwd,
		ExtraAllowedDirs: e.extraDirs,
		BaseInstructions: e.baseInstructions,
		HostInstructions: hostInstr,
		ReplaceBase:      replaceBase,
		ProjectContext:   projectCtx,
		Skills:           skills,
		Tools:            tools,
		Meta:             meta,
	})
	if err != nil {
		return SystemPrompt{}, nil, records, err
	}

	records, err = e.maybeCompact(ctx, store, sessionID, step, model, records, lastUsage, meta, keepFrom)
	if err != nil {
		return SystemPrompt{}, nil, records, err
	}

	msgs, err := e.historyView.Project(ctx, records)
	if err != nil {
		return SystemPrompt{}, nil, records, err
	}
	return sysPrompt, msgs, records, nil
}

func (e *Agent) maybeCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	model string,
	records []Record,
	lastUsage Usage,
	meta map[string]any,
	keepFrom string,
) ([]Record, error) {
	if e.compactTrigger == nil || e.compactor == nil {
		return records, nil
	}
	prefix := recordsBefore(records, keepFrom)
	if len(prefix) == 0 {
		return records, nil
	}
	msgs, err := e.historyView.Project(ctx, records)
	if err != nil {
		return records, err
	}
	sysPrompt, err := e.promptComposer.Compose(ctx, PromptState{
		Cwd:              e.cwd,
		ExtraAllowedDirs: e.extraDirs,
		BaseInstructions: e.baseInstructions,
		HostInstructions: e.hostInstructions,
		ReplaceBase:      e.replaceBase,
		Skills:           e.collectSkills(ctx),
		Meta:             meta,
	})
	if err != nil {
		return records, err
	}
	cState := CompactState{
		SessionID:             sessionID,
		Model:                 model,
		ContextWindow:         e.ContextWindow(),
		EstimatedTokens:       e.tokenEstimator.Estimate(sysPrompt, msgs, lastUsage),
		LastUsage:             lastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(records),
		Meta:                  meta,
	}
	ok, reason := e.compactTrigger.ShouldCompact(ctx, cState)
	if !ok {
		return records, nil
	}
	e.emit(Event{Type: EventCompactStart, SessionID: sessionID, Step: step, Status: reason})
	out, cerr := e.compactor.Compact(ctx, cState)
	if cerr != nil {
		e.emit(Event{Type: EventError, SessionID: sessionID, Step: step, Error: "compact failed: " + cerr.Error()})
		e.emit(Event{Type: EventCompactEnd, SessionID: sessionID, Step: step})
		return records, nil
	}
	if strings.TrimSpace(out.Summary) == "" {
		e.emit(Event{Type: EventCompactEnd, SessionID: sessionID, Step: step})
		return records, nil
	}
	records, err = appendRecord(ctx, store, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordCompact,
		Summary:   out.Summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	})
	e.emit(Event{Type: EventCompactEnd, SessionID: sessionID, Step: step})
	return records, err
}

func (e *Agent) Compact(ctx context.Context, sessionID, model string) (string, error) {
	store := e.sessions
	if sessionID == "" {
		return "", errors.New("axle: session id is required")
	}
	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if e.compactor == nil {
		return "", errors.New("axle: compactor is not configured")
	}
	out, err := e.compactor.Compact(ctx, CompactState{
		SessionID:     sessionID,
		Model:         model,
		ContextWindow: e.ContextWindow(),
		Records:       records,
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
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	})
	return out.Summary, err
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

func (e *Agent) callModel(ctx context.Context, sessionID string, step int, stepStarted time.Time, req ModelRequest) (Message, Usage, string, error) {
	streamFn := StreamFunc(e.provider.Stream)
	for i := len(e.modelInterceptors) - 1; i >= 0; i-- {
		streamFn = e.modelInterceptors[i](streamFn)
	}

	var stream ModelStream
	var err error
	for attempt := 0; ; attempt++ {
		stream, err = streamFn(ctx, req)
		if err == nil {
			break
		}
		if e.retry == nil || ctx.Err() != nil {
			return Message{}, Usage{}, "", err
		}
		dec := e.retry.Decide(attempt, err)
		if !dec.Retry {
			return Message{}, Usage{}, "", err
		}
		select {
		case <-ctx.Done():
			return Message{}, Usage{}, "", ctx.Err()
		case <-time.After(dec.Delay):
		}
	}
	defer stream.Close()

	var textBuf, thoughtBuf strings.Builder
	var thoughtSig string
	var calls []ToolCall
	var usage Usage
	var stopReason string
	firstText := false

	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Message{}, usage, "", err
		}
		switch ev.Type {
		case ModelEventTextDelta:
			if ev.Delta != "" {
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
				thoughtBuf.WriteString(ev.Delta)
				e.emit(Event{Type: EventThoughtDelta, SessionID: sessionID, Step: step, Delta: ev.Delta})
			}
			if ev.Signature != "" {
				thoughtSig = ev.Signature
			}
		case ModelEventToolCall:
			if ev.ToolCall != nil {
				c := *ev.ToolCall
				if ev.Signature != "" {
					if c.Meta == nil {
						c.Meta = map[string]any{}
					}
					c.Meta["signature"] = ev.Signature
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
		blocks = append(blocks, ContentBlock{Type: BlockThought, Thought: thoughtBuf.String(), Signature: thoughtSig})
	}
	if textBuf.Len() > 0 {
		tb := TextBlock(textBuf.String())
		if thoughtBuf.Len() == 0 {
			tb.Signature = thoughtSig
		}
		blocks = append(blocks, tb)
	}
	for i := range calls {
		c := calls[i]
		sig := ""
		if c.Meta != nil {
			sig, _ = c.Meta["signature"].(string)
		}
		blocks = append(blocks, ContentBlock{Type: BlockToolCall, ToolCall: &c, Signature: sig})
	}

	msg := Message{
		ID:        uuid.NewString(),
		Role:      RoleAssistant,
		Blocks:    blocks,
		Model:     req.Model,
		Usage:     &usage,
		CreatedAt: time.Now(),
	}
	return msg, usage, stopReason, nil
}

// dispatchTools runs all-read-only batches concurrently while keeping mutating batches sequential.
func (e *Agent) dispatchTools(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, calls []ToolCall) ([]ContentBlock, error) {
	results := make([]ToolResult, len(calls))
	errs := make([]error, len(calls))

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
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func(idx int, c ToolCall) {
				defer wg.Done()
				results[idx], errs[idx] = e.executeTool(ctx, sessionID, step, toolMap, c)
			}(i, call)
		}
		wg.Wait()
	} else {
		for i, call := range calls {
			results[i], errs[i] = e.executeTool(ctx, sessionID, step, toolMap, call)
		}
	}

	blocks := make([]ContentBlock, len(results))
	for i := range results {
		r := results[i]
		blocks[i] = ContentBlock{Type: BlockToolResult, ToolResult: &r}
	}
	for _, err := range errs {
		if err != nil {
			return blocks, err
		}
	}
	return blocks, nil
}

func (e *Agent) executeTool(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall) (ToolResult, error) {
	started := time.Now()
	e.emit(Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})

	t, ok := toolMap[call.Name]
	if !ok {
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}

	e.mu.RLock()
	gk, ap := e.permission, e.approver
	e.mu.RUnlock()
	verdict, err := gk.Evaluate(ctx, call, t.Spec())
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
			return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: aerr.Error(), IsError: true}), aerr
		}
		if !ok {
			return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "tool call rejected by approver", IsError: true}), nil
		}
	}

	execFn := ToolExecFunc(t.Execute)
	for i := len(e.toolInterceptors) - 1; i >= 0; i-- {
		execFn = e.toolInterceptors[i](execFn)
	}

	res, err := execFn(ctx, call)
	if err != nil {
		res = ToolResult{ToolCallID: call.ID, Name: call.Name, Content: err.Error(), IsError: true}
	}
	if res.ToolCallID == "" {
		res.ToolCallID = call.ID
	}
	if res.Name == "" {
		res.Name = call.Name
	}
	if e.truncator != nil {
		res.Content = e.truncator.Truncate(call.Name, res.Content)
	}
	return e.finishTool(sessionID, step, started, res), nil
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
	if len(records) > 0 && rec.ParentID == "" {
		rec.ParentID = records[len(records)-1].ID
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
