package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
)

const (
	DefaultToolTimeout        = 5 * time.Minute
	DefaultMaxToolConcurrency = 8
)

// --- Tool Contracts ---

type Tool interface {
	Spec() ToolSpec
	Execute(ctx context.Context, call ToolCall) (ToolResult, error)
}

type ToolSource interface {
	Tools(ctx context.Context, state ToolSourceState) ([]Tool, error)
}

type ToolSourceFunc func(ctx context.Context, state ToolSourceState) ([]Tool, error)

func (f ToolSourceFunc) Tools(ctx context.Context, state ToolSourceState) ([]Tool, error) {
	return f(ctx, state)
}

type ToolExecFunc func(ctx context.Context, call ToolCall) (ToolResult, error)

type ToolInterceptor func(next ToolExecFunc) ToolExecFunc

// ReadOnlyClassifier is an optional Tool extension classifying whether a specific
// ToolCall is side-effect-free and safe to run concurrently.
type ReadOnlyClassifier interface {
	IsReadOnlyCall(ctx context.Context, call ToolCall) bool
}

// ResourceInspector is an optional Tool extension declaring resource paths touched
// by a specific ToolCall for permission evaluation.
type ResourceInspector interface {
	InspectResources(input json.RawMessage) []ResourceAccess
}

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	ReadOnly    bool            `json:"readOnly,omitempty"`
	Annotations ToolAnnotations `json:"annotations,omitempty"`
	Meta        map[string]any  `json:"meta,omitempty"`
}

type ToolAnnotations struct {
	Title       string          `json:"title,omitempty"`
	Destructive bool            `json:"destructive,omitempty"`
	Interactive bool            `json:"interactive,omitempty"`
	SubAgent    bool            `json:"subagent,omitempty"`
	Shell       bool            `json:"shell,omitempty"`
	Concurrency ToolConcurrency `json:"concurrency,omitempty"`
	RemoteName  string          `json:"remoteName,omitempty"`
	Server      string          `json:"server,omitempty"`
}

type ToolConcurrency string

const (
	ToolConcurrencyDefault   ToolConcurrency = ""
	ToolConcurrencyParallel  ToolConcurrency = "parallel"
	ToolConcurrencyExclusive ToolConcurrency = "exclusive"
)

type ResourceOp string

const (
	ResourceRead  ResourceOp = "read"
	ResourceWrite ResourceOp = "write"
)

type ResourceAccess struct {
	Path string     `json:"path"`
	Op   ResourceOp `json:"op"`
}

type ToolSourceState struct {
	Step      int
	SessionID string
	Meta      map[string]any
}

type ToolCall struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Input             json.RawMessage  `json:"input"`
	Title             string           `json:"title,omitempty"`
	ReadOnly          bool             `json:"readOnly,omitempty"`
	Destructive       bool             `json:"destructive,omitempty"`
	RemoteName        string           `json:"remoteName,omitempty"`
	Server            string           `json:"server,omitempty"`
	Resources         []ResourceAccess `json:"resources,omitempty"`
	Approval          *ApprovalInfo    `json:"approval,omitempty"`
	Signature         string           `json:"signature,omitempty"`
	SignatureProvider string           `json:"signatureProvider,omitempty"`
	Meta              map[string]any   `json:"meta,omitempty"`
}

type ToolResult struct {
	ToolCallID string         `json:"toolCallId"`
	Name       string         `json:"name,omitempty"`
	Content    string         `json:"content"`
	Blocks     []ContentBlock `json:"blocks,omitempty"`
	BlobRef    string         `json:"blobRef,omitempty"`
	ByteCount  int            `json:"byteCount,omitempty"`
	IsError    bool           `json:"isError,omitempty"`
	Locations  []Location     `json:"locations,omitempty"`
	Usage      *Usage         `json:"usage,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

func (r ToolResult) TextContent() string {
	if r.Content != "" {
		return r.Content
	}
	var out string
	for _, b := range r.Blocks {
		if b.Type == BlockText && b.Text != "" {
			if out != "" {
				out += "\n"
			}
			out += b.Text
		}
	}
	return out
}

func (r ToolResult) ContentBlocks() []ContentBlock {
	if len(r.Blocks) > 0 {
		return r.Blocks
	}
	if r.Content != "" {
		return []ContentBlock{TextBlock(r.Content)}
	}
	return nil
}

func (r ToolResult) HasImages() bool {
	for _, b := range r.Blocks {
		if b.Type == BlockImage && b.ImageData != "" {
			return true
		}
	}
	return false
}

type Location struct {
	Path   string `json:"path"`
	Action string `json:"action,omitempty"` // "read" | "write"
	Line   int    `json:"line,omitempty"`
}

// --- Permission & Approval ---

type PermissionAction string

const (
	PermissionPass  PermissionAction = ""
	PermissionAllow PermissionAction = "allow"
	PermissionDeny  PermissionAction = "deny"
	PermissionAsk   PermissionAction = "ask"
)

type PermissionDecision struct {
	Action PermissionAction
	Reason string
}

type PermissionChecker interface {
	Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)
}

type PermissionCheckerFunc func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)

func (f PermissionCheckerFunc) Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
	return f(ctx, call, spec)
}

type ApprovalScope struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
}

type ApprovalInfo struct {
	Dangerous  bool            `json:"dangerous,omitempty"`
	Scopes     []ApprovalScope `json:"scopes,omitempty"`
	BatchItems []string        `json:"batchItems,omitempty"`
}

type Approver interface {
	Approve(ctx context.Context, call ToolCall, reason string) (bool, error)
}

type ApproverFunc func(ctx context.Context, call ToolCall, reason string) (bool, error)

func (f ApproverFunc) Approve(ctx context.Context, call ToolCall, reason string) (bool, error) {
	return f(ctx, call, reason)
}

// DenyApprover returns a fail-closed Approver that rejects every Ask decision.
func DenyApprover() Approver { return denyApprover{} }

type denyApprover struct{}

func (denyApprover) Approve(_ context.Context, _ ToolCall, _ string) (bool, error) {
	return false, nil
}

// UserRejectionError may be returned by an Approver when the user explicitly denies
// a tool call with guidance/feedback.
type UserRejectionError struct {
	Reason string
}

func (e *UserRejectionError) Error() string {
	r := strings.TrimSpace(e.Reason)
	if r == "" {
		return "tool call rejected by user"
	}
	return "tool call rejected by user: " + r
}

func AsUserRejectionError(err error) (*UserRejectionError, bool) {
	var rej *UserRejectionError
	if errors.As(err, &rej) {
		return rej, true
	}
	return nil, false
}

// --- Suspend & Resume ---

var (
	ErrSessionSuspended   = errors.New("runtime: session is suspended awaiting resume")
	ErrNoPendingAction    = errors.New("runtime: session has no pending suspended action")
	ErrInvalidResumeToken = errors.New("runtime: resume token does not match pending action")
)

type SuspendKind string

const (
	SuspendKindApproval SuspendKind = "approval"
	SuspendKindTool     SuspendKind = "tool"
)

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

func Suspend(reason string, payload map[string]any) error {
	var cp map[string]any
	if len(payload) > 0 {
		cp = make(map[string]any, len(payload))
		maps.Copy(cp, payload)
	}
	return &SuspendError{Reason: reason, Payload: cp}
}

func AsSuspendError(err error) (*SuspendError, bool) {
	var se *SuspendError
	if errors.As(err, &se) && se != nil {
		return se, true
	}
	return nil, false
}

func SuspendApprover() Approver { return suspendApprover{} }

func IsSuspendApprover(a Approver) bool {
	_, ok := a.(suspendApprover)
	return ok
}

type suspendApprover struct{}

func (suspendApprover) Approve(_ context.Context, call ToolCall, reason string) (bool, error) {
	if strings.TrimSpace(reason) == "" {
		reason = fmt.Sprintf("approval required for tool %q", call.Name)
	}
	return false, Suspend(reason, map[string]any{"tool": call.Name})
}

// PendingAction describes one suspended tool or approval awaiting external input.
type PendingAction struct {
	Token          string         `json:"token"`
	Kind           SuspendKind    `json:"kind"`
	ToolCall       ToolCall       `json:"toolCall"`
	Reason         string         `json:"reason,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	AssistantMsgID string         `json:"assistantMsgId,omitempty"`
	CreatedAt      time.Time      `json:"createdAt"`
}

// PendingBatch captures the minimal unresolved tool-batch boundary needed to resume
// across process restarts without snapshotting kernel or policy internals.
type PendingBatch struct {
	Action        PendingAction   `json:"action"`
	Completed     []ToolResult    `json:"completedResults,omitempty"`
	Remaining     []ToolCall      `json:"remainingCalls,omitempty"`
	ApprovedIDs   []string        `json:"approvedIds,omitempty"`
	OriginalOrder []string        `json:"originalOrder,omitempty"`
	ParallelUsed  int             `json:"parallelUsed,omitempty"`
	Step          int             `json:"step,omitempty"`
	Model         string          `json:"model,omitempty"`
	Reasoning     ReasoningEffort `json:"reasoning,omitempty"`
}

// ResumeDecision carries the external approval or tool output used to resolve a PendingBatch.
type ResumeDecision struct {
	Token        string
	Approved     *bool
	RejectReason string
	ToolResult   *ToolResult
}

// BatchStats captures factual execution metrics for one completed tool batch.
type BatchStats struct {
	Calls        int
	Errors       int
	ParallelUsed int
}

// BatchResult is the outcome of executing or resuming a batch of tool calls.
type BatchResult struct {
	Calls   []ToolCall
	Blocks  []ContentBlock
	Stats   BatchStats
	Usage   Usage
	Pending *PendingBatch // non-nil when execution suspended mid-batch
}

// --- Tool Invocation Context Helpers ---

type approvedToolCallKey struct{}
type toolCallIDKey struct{}
type runApproverKey struct{}

// WithApprovedCall marks ctx as having already received explicit approval for
// the current tool call so delegated executors do not re-prompt.
func WithApprovedCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvedToolCallKey{}, true)
}

// ClearApprovedCall clears any inherited tool-call approval marker from ctx
// (for example, when entering an isolated child execution scope).
func ClearApprovedCall(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, approvedToolCallKey{}, false)
}

func IsApprovedCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(approvedToolCallKey{}).(bool)
	return v
}

// WithToolCallID binds the active tool call ID onto ctx for nested executors and approvers.
func WithToolCallID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, toolCallIDKey{}, id)
}

func ToolCallIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(toolCallIDKey{}).(string)
	return v
}

// WithRunApprover binds a per-run Approver override onto ctx.
func WithRunApprover(ctx context.Context, ap Approver) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, runApproverKey{}, ap)
}

// RunApproverFromContext returns the per-run Approver bound to ctx, if any.
func RunApproverFromContext(ctx context.Context) (Approver, bool) {
	if ctx == nil {
		return nil, false
	}
	ap, ok := ctx.Value(runApproverKey{}).(Approver)
	return ap, ok && ap != nil
}
