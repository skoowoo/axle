package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Run executes Axle's conversation protocol loop:
//
//  1. Normal entry: ensure no pending suspension, optionally pre-compact, append user input.
//     Resume entry: validate pending token and resume the suspended tool batch.
//  2. Loop: drain steering interrupts -> consult Policy.BeforeModel -> project & call Model
//     (with one reactive overflow shrink) -> append Assistant message -> either execute ToolRunner
//     batch (handling mid-batch Suspend & interrupt drainage) or settle Finish & FollowUp.
//  3. Teardown: emit terminal EventError (when non-cancelled) and EventRunEnd.
func Run(ctx context.Context, deps Deps, in RunInput) (*RunResult, error) {
	if deps.Model == nil {
		return nil, errors.New("runtime: model is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	started := time.Now()
	conv := deps.Conversation
	if conv == nil {
		conv = &memConversation{}
	}
	comp, _ := conv.(Compactor)
	chk, _ := conv.(Checkpointer)

	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		if info, ok := RunInfoFromContext(ctx); ok && info.RunID != "" {
			runID = info.RunID
		} else {
			runID = newID()
		}
	}
	sessionID := in.SessionID
	if sessionID == "" {
		if info, ok := RunInfoFromContext(ctx); ok {
			sessionID = info.SessionID
		}
	}

	st := &runState{
		started:   started,
		runID:     runID,
		sessionID: sessionID,
		model:     in.Model,
		reasoning: in.Reasoning,
		maxTokens: in.MaxTokens,
		reminder:  strings.TrimSpace(in.Reminder),
		respFmt:   in.ResponseFormat,
		meta:      in.Meta,
		deps:      deps,
		conv:      conv,
		comp:      comp,
		chk:       chk,
	}

	// --- 1. Entry: Resume suspended tool batch OR start normal turn ---
	if in.Resume != nil {
		if res, done, err := st.enterResume(ctx, *in.Resume); done {
			return res, err
		}
	} else {
		st.reasoning = NormalizeReasoningEffort(st.reasoning)
		if chk != nil && chk.Pending() != nil {
			return nil, ErrSessionSuspended
		}
		if comp != nil {
			u, err := comp.MaybeCompact(ctx, Usage{})
			st.totalUsage.Add(u)
			if err != nil {
				return nil, err
			}
		}
		userMsg := Message{
			ID:        newID(),
			Role:      RoleUser,
			Blocks:    in.Blocks,
			CreatedAt: time.Now(),
			Meta:      in.Meta,
		}
		if err := conv.Append(ctx, userMsg); err != nil {
			return nil, err
		}
		Emit(ctx, Event{
			Type:      EventRunStart,
			RunID:     runID,
			SessionID: sessionID,
			Status:    "working",
			Meta:      in.Meta,
		})
	}

	// --- 2. Protocol Loop ---
	stopReason := StopEndTurn
	var fatalErr error

	for {
		if err := ctx.Err(); err != nil {
			fatalErr = err
			break
		}

		if err := st.drainInterrupt(ctx); err != nil {
			fatalErr = err
			break
		}

		dec := st.beforeModel(ctx)
		if dec.Action == DecisionStop {
			stopReason = dec.StopReason
			break
		}

		finalTurn := dec.Action == DecisionFinalTurn
		disableTools := finalTurn || deps.Tools == nil
		if finalTurn && dec.StopReason != "" {
			stopReason = dec.StopReason
		}

		resp, err := st.modelStep(ctx, dec, disableTools, finalTurn)
		if err != nil {
			if !finalTurn || errors.Is(err, context.Canceled) {
				fatalErr = err
			}
			break
		}

		if finalTurn {
			break
		}

		calls := resp.Message.ToolCalls()
		if len(calls) == 0 {
			st.lastBatch = BatchStats{}
			if deps.Policy != nil {
				cont, err := deps.Policy.OnFinish(ctx, st.snapshot(st.steps))
				if err != nil {
					fatalErr = err
					break
				}
				if cont {
					continue
				}
			}
			if deps.Inbox != nil {
				if msgs := deps.Inbox.DrainOrClose(); len(msgs) > 0 {
					if err := st.applySteer(ctx, msgs); err != nil {
						fatalErr = err
						break
					}
					continue
				}
			}
			if resp.StopReason != "" {
				stopReason = resp.StopReason
			} else {
				stopReason = StopEndTurn
			}
			break
		}

		// Execute tool batch.
		if deps.Tools == nil {
			fatalErr = errors.New("runtime: model emitted tool calls with no ToolRunner configured")
			break
		}
		batch, err := deps.Tools.RunBatch(ctx, st.steps, resp.Message.ID, calls)
		st.totalUsage.Add(batch.Usage)
		if batch.Pending != nil {
			return st.persistSuspend(ctx, *batch.Pending)
		}
		blocks := batch.Blocks
		if err != nil && errors.Is(err, context.Canceled) {
			blocks = ensureClosedToolResults(calls, blocks)
		}
		if len(blocks) > 0 {
			if aerr := conv.Append(ctx, newToolMessage(blocks)); aerr != nil {
				fatalErr = aerr
				break
			}
		}
		if err != nil {
			fatalErr = err
			break
		}

		if reason, stop, serr := st.settleTools(ctx, batch); serr != nil {
			fatalErr = serr
			break
		} else if stop {
			stopReason = reason
			break
		}
	}

	return st.finish(ctx, stopReason, fatalErr)
}

type runState struct {
	started       time.Time
	runID         string
	sessionID     string
	model         string
	reasoning     ReasoningEffort
	maxTokens     int
	reminder      string
	respFmt       *ResponseFormat
	meta          map[string]any
	deps          Deps
	conv          Conversation
	comp          Compactor
	chk           Checkpointer
	steps         int
	totalUsage    Usage
	lastUsage     Usage
	lastAssistant Message
	lastBatch     BatchStats
}

func (s *runState) enterResume(ctx context.Context, dec ResumeDecision) (*RunResult, bool, error) {
	if s.chk == nil {
		return nil, true, ErrNoPendingAction
	}
	cp := s.chk.Pending()
	if cp == nil {
		return nil, true, ErrNoPendingAction
	}
	if err := validateResume(cp, dec); err != nil {
		return nil, true, err
	}
	resumer, ok := s.deps.Tools.(BatchResumer)
	if !ok {
		return nil, true, errors.New("runtime: tool runner does not support resume")
	}

	if cp.Step > 0 {
		s.steps = cp.Step
	} else {
		s.steps = 1
	}
	if s.model == "" && cp.Model != "" {
		s.model = cp.Model
	}
	if s.reasoning == "" && cp.Reasoning != "" {
		s.reasoning = cp.Reasoning
	}
	s.reasoning = NormalizeReasoningEffort(s.reasoning)

	Emit(ctx, Event{
		Type:      EventRunStart,
		RunID:     s.runID,
		SessionID: s.sessionID,
		Step:      s.steps,
		Status:    "resuming",
		Meta:      s.meta,
	})

	msgs, err := s.conv.Messages(ctx)
	if err != nil {
		res, ferr := s.finish(ctx, StopError, err)
		return res, true, ferr
	}
	assistantMsg, assistantCalls := findAssistantCalls(msgs, cp.Action.AssistantMsgID)
	if assistantMsg != nil {
		s.lastAssistant = *assistantMsg
	}

	batch, err := resumer.ResumeBatch(ctx, s.steps, cp, dec, assistantCalls)
	s.totalUsage.Add(batch.Usage)
	if batch.Pending != nil {
		if rerr := s.chk.ResolvePending(ctx, cp.Action.Token, nil); rerr != nil {
			res, ferr := s.finish(ctx, StopError, rerr)
			return res, true, ferr
		}
		res, serr := s.persistSuspend(ctx, *batch.Pending)
		return res, true, serr
	}
	if err != nil {
		if len(batch.Blocks) > 0 {
			_ = s.chk.ResolvePending(ctx, cp.Action.Token, nil)
			_ = s.conv.Append(ctx, newToolMessage(batch.Blocks))
		}
		res, ferr := s.finish(ctx, StopError, err)
		return res, true, ferr
	}
	if err := s.chk.ResolvePending(ctx, cp.Action.Token, nil); err != nil {
		res, ferr := s.finish(ctx, StopError, err)
		return res, true, ferr
	}
	if err := s.conv.Append(ctx, newToolMessage(batch.Blocks)); err != nil {
		res, ferr := s.finish(ctx, StopError, err)
		return res, true, ferr
	}

	if reason, stop, serr := s.settleTools(ctx, batch); serr != nil {
		res, ferr := s.finish(ctx, StopError, serr)
		return res, true, ferr
	} else if stop {
		res, ferr := s.finish(ctx, reason, nil)
		return res, true, ferr
	}
	return nil, false, nil
}

func (s *runState) modelStep(ctx context.Context, dec Decision, disableTools, finalTurn bool) (ModelResponse, error) {
	nextStep := s.steps + 1
	s.steps = nextStep
	Emit(ctx, Event{
		Type:      EventStepStart,
		RunID:     s.runID,
		SessionID: s.sessionID,
		Step:      s.steps,
		Status:    "thinking",
	})

	stepModel := s.model
	if dec.Model != "" {
		stepModel = dec.Model
	}
	stepReasoning := s.reasoning
	if dec.Reasoning != "" {
		stepReasoning = dec.Reasoning
	}
	stepReminder := joinNonEmpty(s.reminder, dec.Reminder)

	buildReq := func() (ModelRequest, []ToolSpec, error) {
		msgs, err := s.conv.Messages(ctx)
		if err != nil {
			return ModelRequest{}, nil, err
		}
		var specs []ToolSpec
		if !disableTools {
			specs, err = s.deps.Tools.Specs(ctx, s.steps)
			if err != nil {
				return ModelRequest{}, nil, err
			}
		}
		return ModelRequest{
			SessionID:         s.sessionID,
			Step:              s.steps,
			Model:             stepModel,
			Messages:          msgs,
			Tools:             specs,
			Reasoning:         stepReasoning,
			MaxTokens:         s.maxTokens,
			ResponseFormat:    s.respFmt,
			Reminder:          stepReminder,
			SkipStepReminders: finalTurn,
			Meta:              s.meta,
		}, specs, nil
	}

	if !finalTurn && s.comp != nil {
		u, err := s.comp.MaybeCompact(ctx, s.lastUsage)
		s.totalUsage.Add(u)
		if err != nil {
			return ModelResponse{}, err
		}
	}

	req, specs, err := buildReq()
	if err != nil {
		return ModelResponse{}, err
	}

	stepStarted := time.Now()
	resp, err := s.deps.Model.Generate(ctx, req)
	if err != nil && IsContextOverflow(err) && s.comp != nil {
		shrank, cu, cerr := s.comp.Shrink(ctx, "context_overflow")
		s.totalUsage.Add(cu)
		if cerr == nil && shrank {
			if req2, specs2, berr := buildReq(); berr == nil {
				req, specs = req2, specs2
				stepStarted = time.Now()
				resp, err = s.deps.Model.Generate(ctx, req)
			}
		}
	}
	if err != nil {
		return ModelResponse{}, err
	}

	if resp.Message.ID == "" {
		resp.Message.ID = newID()
	}
	if resp.Message.Role == "" {
		resp.Message.Role = RoleAssistant
	}
	if resp.Message.CreatedAt.IsZero() {
		resp.Message.CreatedAt = time.Now()
	}

	s.lastUsage = resp.Usage
	s.totalUsage.Add(resp.Usage)
	s.lastAssistant = resp.Message
	if s.comp != nil {
		if !disableTools {
			s.comp.ObserveStep(resp.System, specs, resp.Usage)
		} else {
			s.comp.ObserveStep(SystemPrompt{}, nil, resp.Usage)
		}
	}

	if err := s.conv.Append(ctx, resp.Message); err != nil {
		return ModelResponse{}, err
	}
	Emit(ctx, Event{
		Type:       EventStepEnd,
		RunID:      s.runID,
		SessionID:  s.sessionID,
		Step:       s.steps,
		Message:    &resp.Message,
		Usage:      &resp.Usage,
		DurationMs: time.Since(stepStarted).Milliseconds(),
		TTFTMs:     resp.TTFTMs,
	})
	return resp, nil
}

func (s *runState) settleTools(ctx context.Context, batch BatchResult) (StopReason, bool, error) {
	s.lastBatch = batch.Stats
	if err := s.drainInterrupt(ctx); err != nil {
		return "", false, err
	}
	if s.deps.Policy != nil {
		dec := s.deps.Policy.AfterTools(ctx, s.snapshot(s.steps), batch.Calls, batch.Blocks)
		if dec.Action == DecisionStop {
			return dec.StopReason, true, nil
		}
	}
	return "", false, nil
}

func (s *runState) beforeModel(ctx context.Context) Decision {
	if s.deps.Policy == nil {
		return Decision{Action: DecisionContinue}
	}
	return s.deps.Policy.BeforeModel(ctx, s.snapshot(s.steps+1))
}

func (s *runState) snapshot(step int) StepState {
	return StepState{
		SessionID:     s.sessionID,
		Step:          step,
		Elapsed:       time.Since(s.started),
		TotalUsage:    s.totalUsage,
		LastBatch:     s.lastBatch,
		LastAssistant: s.lastAssistant,
		HasHistory:    s.steps > 0 || len(s.lastAssistant.Blocks) > 0,
		Meta:          s.meta,
	}
}

func (s *runState) drainInterrupt(ctx context.Context) error {
	if s.deps.Inbox == nil {
		return nil
	}
	msgs := s.deps.Inbox.DrainInterrupt()
	if len(msgs) == 0 {
		return nil
	}
	return s.applySteer(ctx, msgs)
}

func (s *runState) applySteer(ctx context.Context, msgs []SteerMessage) error {
	for i := range msgs {
		sm := msgs[i]
		m := sm.Message
		mode := sm.Mode
		if mode == "" {
			mode = SteerInterrupt
		}
		if m.ID == "" {
			m.ID = newID()
		}
		if m.Role == "" {
			m.Role = RoleUser
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = time.Now()
		}
		m.SteerMode = mode
		if err := s.conv.Append(ctx, m); err != nil {
			return err
		}
		Emit(ctx, Event{
			Type:      EventSteer,
			RunID:     s.runID,
			SessionID: s.sessionID,
			Step:      s.steps,
			Status:    string(mode),
			Message:   &m,
		})
	}
	if s.deps.Policy != nil {
		s.deps.Policy.OnInput(ctx)
	}
	return nil
}

func (s *runState) persistSuspend(ctx context.Context, batch PendingBatch) (*RunResult, error) {
	if s.chk == nil {
		return s.finish(ctx, StopError, errors.New("runtime: conversation does not support suspension"))
	}
	if batch.Action.Token == "" {
		batch.Action.Token = newID()
	}
	if batch.Action.CreatedAt.IsZero() {
		batch.Action.CreatedAt = time.Now()
	}
	batch.Step = s.steps
	batch.Model = s.model
	batch.Reasoning = s.reasoning

	if err := s.chk.Suspend(ctx, batch); err != nil {
		return s.finish(ctx, StopError, err)
	}
	action := batch.Action
	Emit(ctx, Event{
		Type:          EventSuspended,
		RunID:         s.runID,
		SessionID:     s.sessionID,
		Step:          s.steps,
		PendingAction: &action,
		StopReason:    StopSuspended,
	})
	Emit(ctx, Event{
		Type:       EventRunEnd,
		RunID:      s.runID,
		SessionID:  s.sessionID,
		Step:       s.steps,
		Usage:      &s.totalUsage,
		StopReason: StopSuspended,
		DurationMs: time.Since(s.started).Milliseconds(),
	})
	var undelivered []SteerMessage
	if s.deps.Inbox != nil {
		undelivered = s.deps.Inbox.Close()
	}
	return &RunResult{
		RunID:           s.runID,
		SessionID:       s.sessionID,
		Message:         s.lastAssistant,
		Steps:           s.steps,
		TotalUsage:      s.totalUsage,
		LastInputTokens: s.lastUsage.PromptTokens(),
		StopReason:      StopSuspended,
		PendingAction:   &action,
		Undelivered:     undelivered,
		Duration:        time.Since(s.started),
	}, nil
}

func (s *runState) finish(ctx context.Context, stopReason StopReason, err error) (*RunResult, error) {
	if err != nil {
		if errors.Is(err, context.Canceled) {
			stopReason = StopCancelled
		} else {
			stopReason = StopError
			kind, retryable := ClassifyError(err)
			Emit(ctx, Event{
				Type:      EventError,
				RunID:     s.runID,
				SessionID: s.sessionID,
				Step:      s.steps,
				Error:     err.Error(),
				ErrorKind: kind,
				Retryable: retryable,
			})
		}
	} else if stopReason == "" {
		stopReason = StopEndTurn
	}

	var finalMsg *Message
	if err == nil && len(s.lastAssistant.Blocks) > 0 {
		cp := s.lastAssistant
		finalMsg = &cp
	}
	Emit(ctx, Event{
		Type:       EventRunEnd,
		RunID:      s.runID,
		SessionID:  s.sessionID,
		Step:       s.steps,
		Message:    finalMsg,
		Usage:      &s.totalUsage,
		StopReason: stopReason,
		DurationMs: time.Since(s.started).Milliseconds(),
	})

	var undelivered []SteerMessage
	if s.deps.Inbox != nil {
		undelivered = s.deps.Inbox.Close()
	}
	res := &RunResult{
		RunID:           s.runID,
		SessionID:       s.sessionID,
		Steps:           s.steps,
		TotalUsage:      s.totalUsage,
		LastInputTokens: s.lastUsage.PromptTokens(),
		StopReason:      stopReason,
		Undelivered:     undelivered,
		Duration:        time.Since(s.started),
	}
	if err == nil || stopReason == StopCancelled {
		res.Message = s.lastAssistant
	}
	return res, err
}

// --- Pure Internal Helpers ---

type memConversation struct {
	msgs []Message
}

func (m *memConversation) Messages(_ context.Context) ([]Message, error) {
	out := make([]Message, len(m.msgs))
	copy(out, m.msgs)
	return out, nil
}

func (m *memConversation) Append(_ context.Context, msgs ...Message) error {
	m.msgs = append(m.msgs, msgs...)
	return nil
}

func validateResume(cp *PendingBatch, dec ResumeDecision) error {
	if dec.Token == "" || dec.Token != cp.Action.Token {
		return ErrInvalidResumeToken
	}
	switch cp.Action.Kind {
	case SuspendKindTool:
		if dec.ToolResult == nil {
			return errors.New("runtime: resume requires ToolResult for tool suspension")
		}
	case SuspendKindApproval:
		if dec.Approved == nil && dec.ToolResult == nil {
			return errors.New("runtime: resume requires Approved (or ToolResult) for approval suspension")
		}
	}
	return nil
}

func findAssistantCalls(msgs []Message, id string) (*Message, []ToolCall) {
	if id != "" {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].ID == id {
				m := msgs[i]
				return &m, m.ToolCalls()
			}
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleAssistant {
			if calls := msgs[i].ToolCalls(); len(calls) > 0 {
				m := msgs[i]
				return &m, calls
			}
		}
	}
	return nil, nil
}

func ensureClosedToolResults(calls []ToolCall, blocks []ContentBlock) []ContentBlock {
	seen := make(map[string]bool, len(blocks))
	for _, b := range blocks {
		if b.ToolResult != nil {
			seen[b.ToolResult.ToolCallID] = true
		}
	}
	out := append([]ContentBlock(nil), blocks...)
	for _, c := range calls {
		if !seen[c.ID] {
			tr := ToolResult{
				ToolCallID: c.ID,
				Name:       c.Name,
				Content:    "[tool execution interrupted]",
				IsError:    true,
			}
			out = append(out, ContentBlock{Type: BlockToolResult, ToolResult: &tr})
		}
	}
	return out
}

func newToolMessage(blocks []ContentBlock) Message {
	return Message{
		ID:        newID(),
		Role:      RoleTool,
		Blocks:    blocks,
		CreatedAt: time.Now(),
	}
}

func joinNonEmpty(parts ...string) string {
	var clean []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			clean = append(clean, t)
		}
	}
	return strings.Join(clean, "\n\n")
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}
