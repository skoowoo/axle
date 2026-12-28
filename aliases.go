package axle

import (
	"context"
	"errors"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

// Provider & multi-model routing types.
type (
	Provider       = runtime.Provider
	Router         = provider.Router
	RouterConfig   = provider.RouterConfig
	EndpointConfig = provider.EndpointConfig
)

// MaybeRunTrampoline must be called as the very first line of main() in Linux
// Go binaries embedding Axle so child processes can apply Landlock sandbox
// rules cleanly via self-exec. It is a no-op on non-Linux platforms and during
// normal execution.
func MaybeRunTrampoline() {
	agsh.MaybeRunTrampoline()
}

// BuildRouter constructs a shared, thread-safe multi-provider Router whose
// credentials can be hot-reloaded via Router.Reload.
func BuildRouter(cfg RouterConfig) *Router {
	return provider.BuildRouter(cfg)
}

// Core agent execution, session, and suspend/resume types.
type (
	Agent                = runtime.Agent
	AgentOption          = runtime.Option
	RunInput             = runtime.RunInput
	RunResult            = runtime.RunResult
	RunInfo              = runtime.RunInfo
	ResumeInput          = runtime.ResumeInput
	PendingAction        = runtime.PendingAction
	SuspendKind          = runtime.SuspendKind
	SessionStore         = runtime.SessionStore
	Record               = runtime.Record
	RecordKind           = runtime.RecordKind
	SkillSource          = runtime.SkillSource
	SkillMeta            = runtime.SkillMeta
	RunReminder          = runtime.RunReminder
	RunReminderFunc      = runtime.RunReminderFunc
	RunState             = runtime.RunState
	StepReminder         = runtime.StepReminder
	StepReminderFunc     = runtime.StepReminderFunc
	StepState            = runtime.StepState
	StopCondition        = runtime.StopCondition
	StopConditionFunc    = runtime.StopConditionFunc
	StopState            = runtime.StopState
	ModelInterceptor     = runtime.ModelInterceptor
	ToolInterceptor      = runtime.ToolInterceptor
	StreamFunc           = runtime.StreamFunc
	ModelRequest         = runtime.ModelRequest
	ModelStream          = runtime.ModelStream
	ModelEvent           = runtime.ModelEvent
	ModelEventType       = runtime.ModelEventType
	ToolExecFunc         = runtime.ToolExecFunc
	RetryPolicy          = runtime.RetryPolicy
	RetryPolicyFunc      = runtime.RetryPolicyFunc
	RetryDecision        = runtime.RetryDecision
	PromptComposer       = runtime.PromptComposer
	PromptComposerFunc   = runtime.PromptComposerFunc
	PromptState          = runtime.PromptState
	SystemPrompt         = runtime.SystemPrompt
	ProjectContextSource = runtime.ProjectContextSource
	ProjectContextFunc   = runtime.ProjectContextFunc
	OutputTruncator      = runtime.OutputTruncator
	OutputTruncatorFunc  = runtime.OutputTruncatorFunc
	Compactor            = runtime.Compactor
	CompactorFunc        = runtime.CompactorFunc
	CompactOutput        = runtime.CompactOutput
	CompactTrigger       = runtime.CompactTrigger
	CompactTriggerFunc   = runtime.CompactTriggerFunc
	CompactState         = runtime.CompactState
	HistoryView          = runtime.HistoryView
	HistoryViewFunc      = runtime.HistoryViewFunc
	TokenEstimator       = runtime.TokenEstimator
	TokenEstimatorFunc   = runtime.TokenEstimatorFunc
	UserRejectionError   = runtime.UserRejectionError
)

const (
	ModelEventTextDelta    = runtime.ModelEventTextDelta
	ModelEventThoughtDelta = runtime.ModelEventThoughtDelta
	ModelEventToolCall     = runtime.ModelEventToolCall
	ModelEventUsage        = runtime.ModelEventUsage
	ModelEventDone         = runtime.ModelEventDone
)

const (
	SuspendKindApproval = runtime.SuspendKindApproval
	SuspendKindTool     = runtime.SuspendKindTool
)

const (
	RecordMessage = runtime.RecordMessage
	RecordCompact = runtime.RecordCompact
	RecordPrune   = runtime.RecordPrune
	RecordMeta    = runtime.RecordMeta
	RecordSuspend = runtime.RecordSuspend
	RecordResume  = runtime.RecordResume
)

var (
	ErrSessionSuspended   = runtime.ErrSessionSuspended
	ErrNoPendingAction    = runtime.ErrNoPendingAction
	ErrInvalidResumeToken = runtime.ErrInvalidResumeToken
)

// Suspend pauses an active run from inside a Tool or Approver and persists a
// cross-process resumable checkpoint.
func Suspend(reason string, payload map[string]any) error {
	return runtime.Suspend(reason, payload)
}

// SuspendApprover returns an Approver that suspends the run on Ask decisions
// for external/async approval (IM cards, web consoles, webhooks).
func SuspendApprover() Approver { return runtime.SuspendApprover() }

// DenyApprover returns a fail-closed Approver that rejects every Ask decision.
func DenyApprover() Approver { return runtime.DenyApprover() }

// RunInfoFromContext returns per-invocation RunID, SessionID, and Meta inside
// tools, interceptors, approvers, and context sources.
func RunInfoFromContext(ctx context.Context) (RunInfo, bool) {
	return runtime.RunInfoFromContext(ctx)
}

// Structured output types and helpers.
type (
	ResponseFormat     = runtime.ResponseFormat
	TypedResult[T any] = runtime.TypedResult[T]
	TypedOption[T any] = runtime.TypedOption[T]
)

// RunTyped runs a turn on h and decodes the final answer into T using a JSON
// Schema derived from T, with automatic self-repair retries.
func RunTyped[T any](ctx context.Context, h *Harness, in RunInput, opts ...TypedOption[T]) (*TypedResult[T], error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	return runtime.RunTyped[T](ctx, h.Agent, in, opts...)
}

func WithTypedRetries[T any](n int) TypedOption[T] { return runtime.WithTypedRetries[T](n) }
func WithTypedName[T any](name string) TypedOption[T] {
	return runtime.WithTypedName[T](name)
}
func WithTypedValidator[T any](fn func(T) error) TypedOption[T] {
	return runtime.WithTypedValidator[T](fn)
}

// Content, messages, and reasoning effort.
type (
	Role             = runtime.Role
	BlockType        = runtime.BlockType
	ContentBlock     = runtime.ContentBlock
	Message          = runtime.Message
	Usage            = runtime.Usage
	Location         = runtime.Location
	ReasoningEffort  = runtime.ReasoningEffort
	ImageFileOptions = workspace.ImageFileOptions
)

const (
	RoleUser      = runtime.RoleUser
	RoleAssistant = runtime.RoleAssistant
	RoleTool      = runtime.RoleTool

	BlockText       = runtime.BlockText
	BlockThought    = runtime.BlockThought
	BlockImage      = runtime.BlockImage
	BlockToolCall   = runtime.BlockToolCall
	BlockToolResult = runtime.BlockToolResult

	ReasoningNone    = runtime.ReasoningNone
	ReasoningLow     = runtime.ReasoningLow
	ReasoningMedium  = runtime.ReasoningMedium
	ReasoningHigh    = runtime.ReasoningHigh
	ReasoningMax     = runtime.ReasoningMax
	DefaultReasoning = runtime.DefaultReasoning
)

func ParseReasoningEffort(s string) (ReasoningEffort, bool) {
	return runtime.ParseReasoningEffort(s)
}

func NormalizeReasoningEffort(r ReasoningEffort) ReasoningEffort {
	return runtime.NormalizeReasoningEffort(r)
}

func TextBlock(text string) ContentBlock { return runtime.TextBlock(text) }
func ImageBase64Block(mimeType, b64 string) ContentBlock {
	return runtime.ImageBase64Block(mimeType, b64)
}

// ImageFileBlock reads a local image file and encodes it as an image ContentBlock.
func ImageFileBlock(path string, opts ImageFileOptions) (ContentBlock, error) {
	return workspace.ImageFileBlock(path, opts)
}

// ImageFileBlocks reads multiple local image files into image ContentBlocks.
func ImageFileBlocks(paths []string, opts ImageFileOptions) ([]ContentBlock, error) {
	return workspace.ImageFileBlocks(paths, opts)
}

// Streaming events, normalized stop reasons, and structured error kinds.
type (
	Event         = runtime.Event
	EventType     = runtime.EventType
	EventSink     = runtime.EventSink
	EventSinkFunc = runtime.EventSinkFunc
	ErrorKind     = runtime.ErrorKind
)

const (
	EventRunStart     = runtime.EventRunStart
	EventStepStart    = runtime.EventStepStart
	EventStepEnd      = runtime.EventStepEnd
	EventTextDelta    = runtime.EventTextDelta
	EventThoughtDelta = runtime.EventThoughtDelta
	EventToolStart    = runtime.EventToolStart
	EventToolEnd      = runtime.EventToolEnd
	EventCompactStart = runtime.EventCompactStart
	EventCompactEnd   = runtime.EventCompactEnd
	EventUsage        = runtime.EventUsage
	EventStatus       = runtime.EventStatus
	EventSteer        = runtime.EventSteer
	EventSuspended    = runtime.EventSuspended
	EventSubAgent     = runtime.EventSubAgent
	EventError        = runtime.EventError
	EventRunEnd       = runtime.EventRunEnd

	StopEndTurn     = runtime.StopEndTurn
	StopMaxSteps    = runtime.StopMaxSteps
	StopMaxTokens   = runtime.StopMaxTokens
	StopTokenBudget = runtime.StopTokenBudget
	StopMaxDuration = runtime.StopMaxDuration
	StopDoomLoop    = runtime.StopDoomLoop
	StopRefusal     = runtime.StopRefusal
	StopSuspended   = runtime.StopSuspended
	StopCancelled   = runtime.StopCancelled
	StopError       = runtime.StopError

	ErrKindAuth            = runtime.ErrKindAuth
	ErrKindRateLimit       = runtime.ErrKindRateLimit
	ErrKindContextOverflow = runtime.ErrKindContextOverflow
	ErrKindBadRequest      = runtime.ErrKindBadRequest
	ErrKindServer          = runtime.ErrKindServer
	ErrKindNetwork         = runtime.ErrKindNetwork
	ErrKindUnknown         = runtime.ErrKindUnknown
)

// ClassifyError extracts a stable ErrorKind and retryability flag from err.
func ClassifyError(err error) (ErrorKind, bool) { return runtime.ClassifyError(err) }

// Tool definitions and typed constructors.
type (
	Tool               = runtime.Tool
	ToolSpec           = runtime.ToolSpec
	ToolCall           = runtime.ToolCall
	ToolResult         = runtime.ToolResult
	ToolSource         = runtime.ToolSource
	ToolSourceFunc     = runtime.ToolSourceFunc
	ReadOnlyClassifier = runtime.ReadOnlyClassifier
	FuncToolOption     = tool.FuncToolOption
	QuestionPrompter   = tool.QuestionPrompter
)

func NewFuncTool[In any](name, description string, fn func(ctx context.Context, in In) (string, error), opts ...FuncToolOption) Tool {
	return tool.NewFuncTool(name, description, fn, opts...)
}

func NewTypedTool[In any](name, description string, fn func(ctx context.Context, in In) (ToolResult, error), opts ...FuncToolOption) Tool {
	return tool.NewTypedTool(name, description, fn, opts...)
}

func FuncToolReadOnly() FuncToolOption                { return tool.FuncToolReadOnly() }
func FuncToolDestructive() FuncToolOption             { return tool.FuncToolDestructive() }
func FuncToolMeta(meta map[string]any) FuncToolOption { return tool.FuncToolMeta(meta) }

// Permissions and approval hooks.
type (
	PermissionMode       = permission.Mode
	PermissionPolicy     = runtime.PermissionPolicy
	PermissionPolicyFunc = runtime.PermissionPolicyFunc
	PermissionDecision   = runtime.PermissionDecision
	PermissionAction     = runtime.PermissionAction
	Approver             = runtime.Approver
	ApproverFunc         = runtime.ApproverFunc
)

const (
	ModeReadOnly   = permission.ModeReadOnly
	ModeSupervised = permission.ModeSupervised
	ModeStandard   = permission.ModeStandard
	ModePermissive = permission.ModePermissive

	PermissionPass  = runtime.PermissionPass
	PermissionAllow = runtime.PermissionAllow
	PermissionDeny  = runtime.PermissionDeny
	PermissionAsk   = runtime.PermissionAsk
)

func DenyOnAsk(base PermissionPolicy) PermissionPolicy { return permission.DenyOnAsk(base) }
func ComposePermissionPolicies(policies ...PermissionPolicy) PermissionPolicy {
	return runtime.ComposePermissionPolicies(policies...)
}
func MaxDuration(limit time.Duration) StopCondition { return runtime.MaxDuration(limit) }
