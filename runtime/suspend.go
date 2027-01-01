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

// --- Errors & Signals ---

var (
	// ErrSessionSuspended is returned by Agent.Run when the session has an unresolved
	// suspended checkpoint. Call Agent.ResumeSuspended or Agent.CancelPending first.
	ErrSessionSuspended = errors.New("agent: session is suspended awaiting resume")

	// ErrNoPendingAction is returned by Agent.ResumeSuspended or Agent.CancelPending when no
	// unresolved suspended checkpoint exists for the session.
	ErrNoPendingAction = errors.New("agent: session has no pending suspended action")

	// ErrInvalidResumeToken is returned by Agent.ResumeSuspended when the provided Token does
	// not match the active PendingAction.Token (or was already resumed).
	ErrInvalidResumeToken = errors.New("agent: resume token does not match pending action")
)

// SuspendKind indicates why a Run paused and what Agent.ResumeSuspended expects.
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

// SuspendApprover returns an Approver that always pauses the Run for external/async
// approval instead of blocking a goroutine. Hosts inspect RunResult.PendingAction and
// later call Agent.ResumeSuspended with Approved: true/false.
func SuspendApprover() Approver {
	return suspendApprover{}
}

// IsSuspendApprover reports whether a is the built-in asynchronous SuspendApprover.
func IsSuspendApprover(a Approver) bool {
	_, ok := a.(suspendApprover)
	return ok
}

// --- Checkpoint & Resume Contracts ---

// PendingAction describes the suspended action awaiting external input via Agent.ResumeSuspended.
type PendingAction struct {
	Token          string         `json:"token"`
	Kind           SuspendKind    `json:"kind"`
	ToolCall       ToolCall       `json:"toolCall"`
	Reason         string         `json:"reason,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	AssistantMsgID string         `json:"assistantMsgId,omitempty"`
	CreatedAt      time.Time      `json:"createdAt"`
}

// SuspendCheckpoint is persisted in a RecordSuspend log entry so Agent.ResumeSuspended can
// reconstruct the exact mid-batch execution state in any process.
type SuspendCheckpoint struct {
	Action                PendingAction   `json:"action"`
	CompletedResults      []ToolResult    `json:"completedResults,omitempty"`
	RemainingCalls        []ToolCall      `json:"remainingCalls,omitempty"`
	OriginalOrder         []string        `json:"originalOrder,omitempty"`
	Model                 string          `json:"model,omitempty"`
	Reasoning             ReasoningEffort `json:"reasoning,omitempty"`
	Reminder              string          `json:"reminder,omitempty"`
	ResponseFormat        *ResponseFormat `json:"responseFormat,omitempty"`
	KeepFrom              string          `json:"keepFrom,omitempty"`
	Meta                  map[string]any  `json:"meta,omitempty"`
	Step                  int             `json:"step,omitempty"`
	TotalUsage            Usage           `json:"totalUsage,omitempty"`
	ElapsedMs             int64           `json:"elapsedMs,omitempty"`
	ConsecutiveToolErrors int             `json:"consecutiveToolErrors,omitempty"`
	RepeatFailCount       int             `json:"repeatFailCount,omitempty"`
	LastFailSig           string          `json:"lastFailSig,omitempty"`
	ParallelUsed          int             `json:"parallelUsed,omitempty"`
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

// --- Pending Inspection, Cancellation & Resume ---

// HasActiveSuspension reports whether records contain an unresolved
// SuspendCheckpoint whose ResumeToken has not been matched by a subsequent
// RecordResume.
func HasActiveSuspension(records []Record) bool {
	return activeCheckpoint(records) != nil
}

// Pending inspects sessionID and returns its active unresolved PendingAction,
// or (nil, nil) if the session is not suspended.
func (a *Agent) Pending(ctx context.Context, sessionID string) (*PendingAction, error) {
	if sessionID == "" {
		return nil, nil
	}
	_, cp, err := loadCheckpoint(ctx, a.sessions, sessionID)
	if err != nil || cp == nil {
		return nil, err
	}
	act := cp.Action
	return &act, nil
}

// CancelPending resolves an unresolved suspended checkpoint by recording cancelled
// tool results for the pending and remaining calls, leaving the session ready for new Runs.
func (a *Agent) CancelPending(ctx context.Context, sessionID string, reason string) error {
	if sessionID == "" {
		return ErrNoPendingAction
	}
	records, cp, release, err := a.admitExistingSession(ctx, a.sessions, sessionID)
	if err != nil {
		return err
	}
	defer release()
	if cp == nil {
		return ErrNoPendingAction
	}
	if strings.TrimSpace(reason) == "" {
		reason = "suspended action cancelled"
	}
	records, err = AppendRecord(ctx, a.sessions, sessionID, records,
		newResumeRecord(cp.Action.Token, map[string]any{"cancelled": true, "reason": reason}))
	if err != nil {
		return err
	}
	_, err = AppendRecord(ctx, a.sessions, sessionID, records, newToolResultRecord(cp.cancelledResultBlocks(reason)))
	return err
}

// ResumeSuspended continues a suspended session from its persisted checkpoint—even from a
// brand-new Agent instance or process—after an external approval or async tool completes.
func (a *Agent) ResumeSuspended(ctx context.Context, in ResumeInput) (*RunResult, error) {
	started := time.Now()
	if in.SessionID == "" {
		return nil, ErrNoPendingAction
	}
	records, cp, release, err := a.admitExistingSession(ctx, a.sessions, in.SessionID)
	if err != nil {
		return nil, err
	}
	defer release()
	if cp == nil {
		return nil, ErrNoPendingAction
	}
	if err := cp.validateResume(in); err != nil {
		return nil, err
	}

	cfg := a.resumeLoopConfig(cp, in, records, started)
	ctx, _ = withRunContext(ctx, uuid.NewString(), in.SessionID, in.Sink, a.effectiveApprover(in.Approver), cfg.meta)
	return a.newLoop(ctx, cfg).run(ctx)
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
