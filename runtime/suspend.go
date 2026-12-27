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

var (
	// ErrSessionSuspended is returned by Agent.Run when the session has an unresolved
	// suspended checkpoint. Call Agent.Resume or Agent.CancelPending first.
	ErrSessionSuspended = errors.New("agent: session is suspended awaiting resume")

	// ErrNoPendingAction is returned by Agent.Resume or Agent.CancelPending when no
	// unresolved suspended checkpoint exists for the session.
	ErrNoPendingAction = errors.New("agent: session has no pending suspended action")

	// ErrInvalidResumeToken is returned by Agent.Resume when the provided Token does
	// not match the active PendingAction.Token (or was already resumed).
	ErrInvalidResumeToken = errors.New("agent: resume token does not match pending action")
)

// SuspendKind indicates why a Run paused and what Agent.Resume expects.
type SuspendKind string

const (
	// SuspendKindApproval means an Approver paused the run for external human approval.
	SuspendKindApproval SuspendKind = "approval"
	// SuspendKindTool means a Tool paused the run awaiting an external async result.
	SuspendKindTool SuspendKind = "tool"
)

// SuspendError is returned by Tool.Execute or Approver.Approve to cleanly pause a Run
// and persist a resumable checkpoint (usable across process restarts).
type SuspendError struct {
	Reason  string
	Payload map[string]any
}

func (e *SuspendError) Error() string {
	if e == nil || e.Reason == "" {
		return "agent run suspended"
	}
	return "agent run suspended: " + e.Reason
}

// Suspend creates a SuspendError that pauses the active Run with optional metadata
// (e.g. external job ID, approval card context, webhook correlation ID).
func Suspend(reason string, payload map[string]any) error {
	var cp map[string]any
	if len(payload) > 0 {
		cp = make(map[string]any, len(payload))
		maps.Copy(cp, payload)
	}
	return &SuspendError{Reason: reason, Payload: cp}
}

// AsSuspendError extracts a *SuspendError from err if present.
func AsSuspendError(err error) (*SuspendError, bool) {
	var se *SuspendError
	if errors.As(err, &se) && se != nil {
		return se, true
	}
	return nil, false
}

type suspendApprover struct{}

func (suspendApprover) Approve(_ context.Context, call ToolCall, reason string) (bool, error) {
	if strings.TrimSpace(reason) == "" {
		reason = fmt.Sprintf("approval required for tool %q", call.Name)
	}
	return false, Suspend(reason, map[string]any{
		"tool": call.Name,
	})
}

// SuspendApprover returns an Approver that always pauses the Run for external/async
// approval instead of blocking a goroutine. Hosts inspect RunResult.Suspended and
// later call Agent.Resume with Approved: true/false.
func SuspendApprover() Approver {
	return suspendApprover{}
}

// IsSuspendApprover reports whether a is the built-in asynchronous SuspendApprover.
func IsSuspendApprover(a Approver) bool {
	_, ok := a.(suspendApprover)
	return ok
}

// PendingAction describes the suspended action awaiting external input via Agent.Resume.
type PendingAction struct {
	Token          string         `json:"token"`
	Kind           SuspendKind    `json:"kind"`
	ToolCall       ToolCall       `json:"toolCall"`
	Reason         string         `json:"reason,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	AssistantMsgID string         `json:"assistantMsgId,omitempty"`
	CreatedAt      time.Time      `json:"createdAt"`
}

// SuspendCheckpoint is persisted in a RecordSuspend log entry so Agent.Resume can
// reconstruct the exact mid-batch execution state in any process.
type SuspendCheckpoint struct {
	Action           PendingAction   `json:"action"`
	CompletedResults []ToolResult    `json:"completedResults,omitempty"`
	RemainingCalls   []ToolCall      `json:"remainingCalls,omitempty"`
	OriginalOrder    []string        `json:"originalOrder,omitempty"`
	Model            string          `json:"model,omitempty"`
	Reasoning        ReasoningEffort `json:"reasoning,omitempty"`
	Reminder         string          `json:"reminder,omitempty"`
	ResponseFormat   *ResponseFormat `json:"responseFormat,omitempty"`
	KeepFrom         string          `json:"keepFrom,omitempty"`
	Meta             map[string]any  `json:"meta,omitempty"`
}

// ResumeInput carries the external decision or tool output needed to resume a
// suspended session.
type ResumeInput struct {
	SessionID string
	Token     string // must match PendingAction.Token

	// For SuspendKindApproval: set Approved to execute (true) or reject (false) the tool.
	Approved     *bool
	RejectReason string

	// For SuspendKindTool (or to directly supply the output of an approved tool):
	ToolResult *ToolResult

	// Optional overrides; unset fields inherit from the persisted checkpoint or Agent defaults.
	Model          string
	Reasoning      ReasoningEffort
	Reminder       string
	ResponseFormat *ResponseFormat
	Sink           EventSink // optional per-resume EventSink (serialized alongside Agent-level sinks)
	Approver       Approver  // optional per-resume Approver override
	Meta           map[string]any
}

type internalSuspend struct {
	Kind SuspendKind
	Err  *SuspendError
}

func (s *internalSuspend) Error() string { return s.Err.Error() }

type toolSuspendSignal struct {
	Kind          SuspendKind
	Call          ToolCall
	Err           *SuspendError
	Completed     []ToolResult
	Remaining     []ToolCall
	OriginalOrder []string
}

// activeCheckpoint scans the append-only session records and returns the latest
// unresolved SuspendCheckpoint, or nil if no suspension is active.
func activeCheckpoint(records []Record) *SuspendCheckpoint {
	resolved := map[string]bool{}
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		switch r.Kind {
		case RecordResume:
			if r.ResumeToken != "" {
				resolved[r.ResumeToken] = true
			}
		case RecordSuspend:
			if r.Suspend != nil && r.Suspend.Action.Token != "" {
				if resolved[r.Suspend.Action.Token] {
					return nil
				}
				cp := *r.Suspend
				return &cp
			}
		}
	}
	return nil
}

// PendingAction inspects sessionID and returns its active unresolved PendingAction,
// or (nil, nil) if the session is not suspended.
func (e *Agent) PendingAction(ctx context.Context, sessionID string) (*PendingAction, error) {
	if sessionID == "" {
		return nil, nil
	}
	records, err := e.sessions.Load(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	cp := activeCheckpoint(records)
	if cp == nil {
		return nil, nil
	}
	act := cp.Action
	return &act, nil
}

// CancelPending resolves an unresolved suspended checkpoint by recording cancelled
// tool results for the pending and remaining calls, leaving the session ready for new Runs.
func (e *Agent) CancelPending(ctx context.Context, sessionID string, reason string) error {
	if sessionID == "" {
		return ErrNoPendingAction
	}
	unlock, err := e.lockSession(ctx, sessionID)
	if err != nil {
		return err
	}
	defer unlock()

	records, err := e.sessions.Load(ctx, sessionID)
	if err != nil {
		return err
	}
	cp := activeCheckpoint(records)
	if cp == nil {
		return ErrNoPendingAction
	}
	if strings.TrimSpace(reason) == "" {
		reason = "suspended action cancelled"
	}

	completed := make(map[string]ToolResult, len(cp.CompletedResults)+1+len(cp.RemainingCalls))
	for _, r := range cp.CompletedResults {
		completed[r.ToolCallID] = r
	}
	completed[cp.Action.ToolCall.ID] = ToolResult{
		ToolCallID: cp.Action.ToolCall.ID,
		Name:       cp.Action.ToolCall.Name,
		Content:    "cancelled: " + reason,
		IsError:    true,
	}
	for _, rem := range cp.RemainingCalls {
		completed[rem.ID] = ToolResult{
			ToolCallID: rem.ID,
			Name:       rem.Name,
			Content:    "cancelled: " + reason,
			IsError:    true,
		}
	}

	blocks := orderToolResultBlocks(completed, cp.OriginalOrder)
	records, err = appendRecord(ctx, e.sessions, sessionID, records, Record{
		ID:          uuid.NewString(),
		Kind:        RecordResume,
		ResumeToken: cp.Action.Token,
		CreatedAt:   time.Now(),
		Meta:        map[string]any{"cancelled": true, "reason": reason},
	})
	if err != nil {
		return err
	}
	toolMsg := Message{
		ID:        uuid.NewString(),
		Role:      RoleTool,
		Blocks:    blocks,
		CreatedAt: time.Now(),
	}
	_, err = appendRecord(ctx, e.sessions, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordMessage,
		Message:   &toolMsg,
		CreatedAt: time.Now(),
	})
	return err
}

// Resume continues a suspended session from its persisted checkpoint—even from a
// brand-new Agent instance or process—after an external approval or async tool completes.
func (e *Agent) Resume(ctx context.Context, in ResumeInput) (runRes *RunResult, runErr error) {
	started := time.Now()
	if in.SessionID == "" {
		return nil, ErrNoPendingAction
	}

	unlock, err := e.lockSession(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	records, err := e.sessions.Load(ctx, in.SessionID)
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
			return nil, errors.New("agent: Resume requires ToolResult for tool suspension")
		}
	case SuspendKindApproval:
		if in.Approved == nil && in.ToolResult == nil {
			return nil, errors.New("agent: Resume requires Approved (or ToolResult) for approval suspension")
		}
	}

	model := cp.Model
	if model == "" {
		model = e.model
	}
	if in.Model != "" && in.Model != "default" {
		model = in.Model
	}
	reasoning := cp.Reasoning
	if reasoning == "" {
		reasoning = e.reasoning
	}
	reasoning = NormalizeReasoningEffort(reasoning)
	if parsed, ok := ParseReasoningEffort(string(in.Reasoning)); ok {
		reasoning = parsed
	}
	runReminder := cp.Reminder
	if strings.TrimSpace(in.Reminder) != "" {
		runReminder = strings.TrimSpace(in.Reminder)
	}
	respFmt := cp.ResponseFormat
	if in.ResponseFormat != nil {
		respFmt = in.ResponseFormat
	}
	meta := map[string]any{}
	maps.Copy(meta, cp.Meta)
	maps.Copy(meta, in.Meta)
	ctx, _ = withRunContext(ctx, uuid.NewString(), in.SessionID, in.Sink, in.Approver, meta)

	runSkills := e.collectSkills(ctx)
	var projectCtx string
	if e.projectContext != nil {
		projectCtx = e.projectContext.Load(ctx, e.cwd)
	}

	e.emit(ctx, Event{Type: EventRunStart, SessionID: in.SessionID, Status: "resuming", Meta: meta})
	sq := e.registerActiveRun(in.SessionID)
	defer e.unregisterActiveRun(in.SessionID, sq)

	usageAcc := newUsageAccumulator(e.maxTotalTokens)
	var resumedUsage Usage

	tools, err := e.resolveTools(ctx, 1, in.SessionID, len(runSkills) > 0, HasCompactedOrPrunedHistory(records), meta)
	if err != nil {
		return e.failRun(ctx, in.SessionID, 0, resumedUsage, 0, started, err)
	}
	toolMap := make(map[string]Tool, len(tools))
	for _, t := range tools {
		toolMap[t.Spec().Name] = t
	}

	// Build map of already-completed tool results in this batch.
	completedMap := make(map[string]ToolResult, len(cp.CompletedResults)+1+len(cp.RemainingCalls))
	completedList := append([]ToolResult(nil), cp.CompletedResults...)
	for _, r := range cp.CompletedResults {
		completedMap[r.ToolCallID] = r
	}

	// Helper to re-suspend cleanly (closes previous token and writes a fresh checkpoint).
	reSuspend := func(sig *toolSuspendSignal) (*RunResult, error) {
		var rerr error
		records, rerr = appendRecord(ctx, e.sessions, in.SessionID, records, Record{
			ID:          uuid.NewString(),
			Kind:        RecordResume,
			ResumeToken: cp.Action.Token,
			CreatedAt:   time.Now(),
		})
		if rerr != nil {
			return e.failRun(ctx, in.SessionID, 0, resumedUsage, 0, started, rerr)
		}
		allCompleted := append([]ToolResult(nil), completedList...)
		allCompleted = append(allCompleted, sig.Completed...)
		return e.persistSuspend(ctx, e.sessions, in.SessionID, 0, started, Message{}, resumedUsage, Usage{}, records, suspendPersistInput{
			Kind:           sig.Kind,
			Call:           sig.Call,
			Err:            sig.Err,
			AssistantMsgID: cp.Action.AssistantMsgID,
			Completed:      allCompleted,
			Remaining:      sig.Remaining,
			OriginalOrder:  cp.OriginalOrder,
			Model:          model,
			Reasoning:      reasoning,
			Reminder:       runReminder,
			ResponseFormat: respFmt,
			KeepFrom:       cp.KeepFrom,
			Meta:           meta,
		})
	}

	// 1. Resolve the suspended call itself.
	var resolved ToolResult
	switch {
	case in.ToolResult != nil:
		resolved = *in.ToolResult
		if resolved.ToolCallID == "" {
			resolved.ToolCallID = cp.Action.ToolCall.ID
		}
		if resolved.Name == "" {
			resolved.Name = cp.Action.ToolCall.Name
		}
		e.emit(ctx, Event{
			Type:       EventToolEnd,
			SessionID:  in.SessionID,
			ToolResult: &resolved,
		})
	case cp.Action.Kind == SuspendKindApproval && !*in.Approved:
		reason := strings.TrimSpace(in.RejectReason)
		if reason == "" {
			reason = "tool call rejected by approver"
		}
		resolved = ToolResult{
			ToolCallID: cp.Action.ToolCall.ID,
			Name:       cp.Action.ToolCall.Name,
			Content:    reason,
			IsError:    true,
		}
		e.emit(ctx, Event{
			Type:       EventToolEnd,
			SessionID:  in.SessionID,
			ToolResult: &resolved,
		})
	default:
		// Approved: run the tool directly (permission already granted).
		var execErr error
		usageAcc.setParentUsage(resumedUsage)
		resolved, execErr = e.executeToolApproved(ctx, in.SessionID, 0, toolMap, cp.Action.ToolCall, usageAcc)
		resumedUsage.Add(usageAcc.drainSubUsage())
		if execErr != nil {
			var isusp *internalSuspend
			if errors.As(execErr, &isusp) {
				// Two-stage suspension: user approved the tool, and the tool itself
				// initiated an async operation and suspended for its callback!
				return reSuspend(&toolSuspendSignal{
					Kind:          isusp.Kind,
					Call:          cp.Action.ToolCall,
					Err:           isusp.Err,
					Remaining:     cp.RemainingCalls,
					OriginalOrder: cp.OriginalOrder,
				})
			}
			return e.failRun(ctx, in.SessionID, 0, resumedUsage, 0, started, execErr)
		}
	}
	completedMap[resolved.ToolCallID] = resolved
	completedList = append(completedList, resolved)

	// 2. Run any remaining tool calls from the same batch.
	if len(cp.RemainingCalls) > 0 {
		usageAcc.setParentUsage(resumedUsage)
		remBlocks, suspSig, remErr := e.dispatchTools(ctx, in.SessionID, 0, toolMap, cp.RemainingCalls, sq, usageAcc)
		resumedUsage.Add(usageAcc.drainSubUsage())
		if suspSig != nil {
			return reSuspend(suspSig)
		}
		for _, b := range remBlocks {
			if b.ToolResult != nil {
				completedMap[b.ToolResult.ToolCallID] = *b.ToolResult
				completedList = append(completedList, *b.ToolResult)
			}
		}
		if remErr != nil {
			// Persist resolution + tool results so history stays consistent even on fatal error.
			records, _ = appendRecord(ctx, e.sessions, in.SessionID, records, Record{
				ID:          uuid.NewString(),
				Kind:        RecordResume,
				ResumeToken: cp.Action.Token,
				CreatedAt:   time.Now(),
			})
			toolMsg := Message{
				ID:        uuid.NewString(),
				Role:      RoleTool,
				Blocks:    orderToolResultBlocks(completedMap, cp.OriginalOrder),
				CreatedAt: time.Now(),
			}
			_, _ = appendRecord(ctx, e.sessions, in.SessionID, records, Record{
				ID:        uuid.NewString(),
				Kind:      RecordMessage,
				Message:   &toolMsg,
				CreatedAt: time.Now(),
			})
			return e.failRun(ctx, in.SessionID, 0, resumedUsage, 0, started, remErr)
		}
	}

	// 3. Persist RecordResume (prevents token replay) + the completed RoleTool message.
	records, err = appendRecord(ctx, e.sessions, in.SessionID, records, Record{
		ID:          uuid.NewString(),
		Kind:        RecordResume,
		ResumeToken: cp.Action.Token,
		CreatedAt:   time.Now(),
	})
	if err != nil {
		return e.failRun(ctx, in.SessionID, 0, resumedUsage, 0, started, err)
	}
	toolMsg := Message{
		ID:        uuid.NewString(),
		Role:      RoleTool,
		Blocks:    orderToolResultBlocks(completedMap, cp.OriginalOrder),
		CreatedAt: time.Now(),
	}
	records, err = appendRecord(ctx, e.sessions, in.SessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordMessage,
		Message:   &toolMsg,
		CreatedAt: time.Now(),
	})
	if err != nil {
		return e.failRun(ctx, in.SessionID, 0, resumedUsage, 0, started, err)
	}

	// 4. Continue the shared agent loop!
	return e.runLoop(ctx, loopState{
		started:        started,
		store:          e.sessions,
		sessionID:      in.SessionID,
		model:          model,
		reasoning:      reasoning,
		runReminder:    runReminder,
		responseFormat: respFmt,
		projectCtx:     projectCtx,
		runSkills:      runSkills,
		meta:           meta,
		records:        records,
		userRecID:      cp.KeepFrom,
		totalUsage:     resumedUsage,
		sq:             sq,
	})
}

type suspendPersistInput struct {
	Kind           SuspendKind
	Call           ToolCall
	Err            *SuspendError
	AssistantMsgID string
	Completed      []ToolResult
	Remaining      []ToolCall
	OriginalOrder  []string
	Model          string
	Reasoning      ReasoningEffort
	Reminder       string
	ResponseFormat *ResponseFormat
	KeepFrom       string
	Meta           map[string]any
}

func (e *Agent) persistSuspend(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	steps int,
	started time.Time,
	lastAssistant Message,
	totalUsage Usage,
	lastUsage Usage,
	records []Record,
	in suspendPersistInput,
) (*RunResult, error) {
	action := PendingAction{
		Token:          uuid.NewString(),
		Kind:           in.Kind,
		ToolCall:       in.Call,
		Reason:         in.Err.Reason,
		Payload:        in.Err.Payload,
		AssistantMsgID: in.AssistantMsgID,
		CreatedAt:      time.Now(),
	}
	cp := SuspendCheckpoint{
		Action:           action,
		CompletedResults: in.Completed,
		RemainingCalls:   in.Remaining,
		OriginalOrder:    in.OriginalOrder,
		Model:            in.Model,
		Reasoning:        in.Reasoning,
		Reminder:         in.Reminder,
		ResponseFormat:   in.ResponseFormat,
		KeepFrom:         in.KeepFrom,
		Meta:             in.Meta,
	}
	if _, err := appendRecord(ctx, store, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordSuspend,
		Suspend:   &cp,
		CreatedAt: time.Now(),
	}); err != nil {
		return e.failRun(ctx, sessionID, steps, totalUsage, lastUsage.PromptTokens(), started, err)
	}
	e.emit(ctx, Event{
		Type:          EventSuspended,
		SessionID:     sessionID,
		Step:          steps,
		PendingAction: &action,
		StopReason:    StopSuspended,
	})
	e.emit(ctx, Event{
		Type:       EventRunEnd,
		SessionID:  sessionID,
		Step:       steps,
		Usage:      &totalUsage,
		StopReason: StopSuspended,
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
		StopReason:      StopSuspended,
		PendingAction:   &action,
		Duration:        time.Since(started),
	}, nil
}

func orderToolResultBlocks(completed map[string]ToolResult, order []string) []ContentBlock {
	seen := make(map[string]bool, len(completed))
	out := make([]ContentBlock, 0, len(completed))
	for _, id := range order {
		if r, ok := completed[id]; ok {
			rc := r
			out = append(out, ContentBlock{Type: BlockToolResult, ToolResult: &rc})
			seen[id] = true
		}
	}
	for id, r := range completed {
		if !seen[id] {
			rc := r
			out = append(out, ContentBlock{Type: BlockToolResult, ToolResult: &rc})
		}
	}
	return out
}
