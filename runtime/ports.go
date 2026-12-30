package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Kernel ports consumed by the agent loop, Agent lifecycle, and tool dispatcher.
// Each section leads with its port interfaces and Func adapters, followed by
// their supporting request, state, and result types.
//
// Related contract files:
//   - ports_optional.go: optional capability probes (ReadOnlyClassifier, ResourceInspector, BudgetReporter, AsyncCompactor)
//   - ports_host.go:     host assembly hooks (Extension, ExtensionRegistrar)
//   - event.go:          Event and EventSink

// --- Model ---

type LLMProvider interface {
	ID() string
	Stream(ctx context.Context, req ModelRequest) (ModelStream, error)
}

type ModelStream interface {
	Next() (ModelEvent, error) // io.EOF when finished
	Close() error
}

type StreamFunc func(ctx context.Context, req ModelRequest) (ModelStream, error)

type ModelInterceptor func(next StreamFunc) StreamFunc

type RetryPolicy interface {
	Decide(attempt int, err error) RetryDecision
}

type RetryPolicyFunc func(attempt int, err error) RetryDecision

func (f RetryPolicyFunc) Decide(attempt int, err error) RetryDecision { return f(attempt, err) }

type ModelRequest struct {
	SessionID      string
	Model          string
	System         SystemPrompt
	Messages       []Message
	Tools          []ToolSpec
	Reasoning      ReasoningEffort
	MaxTokens      int
	ResponseFormat *ResponseFormat
	Meta           map[string]any
}

type ModelEventType string

const (
	ModelEventTextDelta    ModelEventType = "text_delta"
	ModelEventThoughtDelta ModelEventType = "thought_delta"
	ModelEventToolCall     ModelEventType = "tool_call"
	ModelEventUsage        ModelEventType = "usage"
	ModelEventDone         ModelEventType = "done"
)

type ModelEvent struct {
	Type       ModelEventType
	Delta      string
	Signature  string
	ToolCall   *ToolCall
	Usage      *Usage
	StopReason string
}

type RetryDecision struct {
	Retry bool
	Delay time.Duration
}

type ModelInfo struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Label         string `json:"label"`
	ContextWindow int    `json:"contextWindow,omitempty"`
	Vision        bool   `json:"vision,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

// --- Session ---

// SessionStore persists and loads session records.
//
// Load returns the active log needed to continue execution: records still stored
// in the live session file, including the latest compaction checkpoint, its
// KeepFrom tail, and any earlier checkpoints retained by the store. Stores that
// rotate older history into archives should also implement session.HistoryReader
// (LoadHistory) so History, Fork, recall_history, and replay surfaces can read
// the complete linear timeline.
type SessionStore interface {
	OpenOrCreate(ctx context.Context, sessionID string, meta SessionMeta) (string, error)
	Append(ctx context.Context, sessionID string, rec Record) error
	Load(ctx context.Context, sessionID string) ([]Record, error)
}

// SessionEngine is the session & context-window subsystem port consumed by the
// runtime microkernel for history projection and synchronous/overflow compaction.
// Engines that also support post-run background pre-compaction may implement
// AsyncCompactor (and io.Closer for shutdown cleanup).
type SessionEngine interface {
	Project(ctx context.Context, records []Record) ([]Message, error)
	MaybeCompact(ctx context.Context, req SessionCompactRequest) ([]Record, *Usage, error)
	ForceCompact(ctx context.Context, req SessionCompactRequest, reason string) ([]Record, *Usage, error)
}

type SessionMeta struct {
	Cwd   string         `json:"cwd,omitempty"`
	Model string         `json:"model,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

// SessionCompactRequest carries per-step or manual compaction context passed
// from the runtime microkernel to its SessionEngine subsystem.
type SessionCompactRequest struct {
	Store         SessionStore
	SessionID     string
	Step          int
	Model         string
	ContextWindow int
	MaxTokens     int
	System        SystemPrompt
	Tools         []ToolSpec
	Records       []Record
	LastUsage     Usage
	Meta          map[string]any
	KeepFrom      string
	SameModel     bool
	Stream        StreamFunc
	Emit          func(Event)
	AcquireLock   func(ctx context.Context, sessionID string) (func(), error)
}

// --- Prompt & Reminder ---

type PromptComposer interface {
	Compose(ctx context.Context, state PromptState) (SystemPrompt, error)
}

type PromptComposerFunc func(ctx context.Context, state PromptState) (SystemPrompt, error)

func (f PromptComposerFunc) Compose(ctx context.Context, state PromptState) (SystemPrompt, error) {
	return f(ctx, state)
}

// Reminder produces an ephemeral <system-reminder> without modifying
// StaticPrefix or persisted history. Register via WithRunReminders (evaluated
// once at the start of Agent.Run and reused across all steps of that run) or
// WithStepReminders (evaluated immediately before each model call for that
// single step only). Return "" when silent.
type Reminder interface {
	Remind(ctx context.Context, state ReminderState) (string, error)
}

type ReminderFunc func(ctx context.Context, state ReminderState) (string, error)

func (f ReminderFunc) Remind(ctx context.Context, state ReminderState) (string, error) {
	return f(ctx, state)
}

// SystemPrompt is the cache-stable system prefix. Per-run and per-step dynamic
// context is attached separately as an ephemeral tail reminder, never here.
type SystemPrompt struct {
	StaticPrefix string
}

// PromptState carries per-step runtime context to the PromptComposer subsystem.
// Static configuration (instructions, workspace directories, project context,
// skills, tool concurrency) is owned directly by the PromptComposer implementation.
type PromptState struct {
	SessionID string
	Tools     []ToolSpec
	Meta      map[string]any
}

// ReminderState carries read-only context passed to Reminder hooks.
// Step is 0 for run-wide reminders (WithRunReminders) and the current 1-based
// step for single-step reminders (WithStepReminders).
type ReminderState struct {
	SessionID string
	Step      int
	Input     []ContentBlock
	Records   []Record
	Meta      map[string]any
}

// --- Tool & Dispatch ---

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

// ToolDispatcher is the tool execution subsystem port consumed by the runtime
// microkernel for parallel/barrier scheduling, admission, suspension, and batch resume.
type ToolDispatcher interface {
	ExecuteBatch(ctx context.Context, req ToolDispatchRequest) (ToolBatchOutcome, *ToolSuspendSignal, error)
	ResumeBatch(ctx context.Context, req ToolResumeRequest) (ToolBatchOutcome, *ToolSuspendSignal, error)
}

type ToolExecFunc func(ctx context.Context, call ToolCall) (ToolResult, error)

type ToolInterceptor func(next ToolExecFunc) ToolExecFunc

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	ReadOnly    bool            `json:"readOnly,omitempty"`
	Annotations ToolAnnotations `json:"annotations,omitempty"`
	Meta        map[string]any  `json:"meta,omitempty"`
}

// ToolAnnotations declares first-class behavioral traits of a Tool so the
// runtime, permission engine, and UI do not rely on tool name heuristics or
// untyped metadata keys.
type ToolAnnotations struct {
	Title       string          `json:"title,omitempty"`
	Destructive bool            `json:"destructive,omitempty"`
	Interactive bool            `json:"interactive,omitempty"`
	SubAgent    bool            `json:"subagent,omitempty"`
	Shell       bool            `json:"shell,omitempty"`
	Concurrency ToolConcurrency `json:"concurrency,omitempty"`
	// RemoteName is the original tool name when the exposed Name is rewritten
	// (for example MCP "server__tool" vs remote "tool").
	RemoteName string `json:"remoteName,omitempty"`
	// Server is the originating remote server name when the tool is proxied.
	Server string `json:"server,omitempty"`
}

// ToolConcurrency declares how the tool dispatcher schedules a tool call
// relative to neighboring calls in the same model turn.
type ToolConcurrency string

const (
	// ToolConcurrencyDefault derives scheduling from existing tool traits:
	// Interactive tools run Exclusive, ReadOnly tools (static or via
	// ReadOnlyClassifier) run Parallel, and other mutating tools run Exclusive.
	ToolConcurrencyDefault ToolConcurrency = ""
	// ToolConcurrencyParallel allows the call to execute concurrently in a wave
	// alongside other parallel-safe calls (bounded by MaxToolConcurrency).
	ToolConcurrencyParallel ToolConcurrency = "parallel"
	// ToolConcurrencyExclusive forces the call to run alone as a serial barrier,
	// waiting for any preceding wave to finish and blocking following calls.
	ToolConcurrencyExclusive ToolConcurrency = "exclusive"
)

// ResourceOp identifies the kind of filesystem/resource access declared by a tool call.
type ResourceOp string

const (
	ResourceRead  ResourceOp = "read"
	ResourceWrite ResourceOp = "write"
)

// ResourceAccess describes a single resource path touched by a tool invocation.
type ResourceAccess struct {
	Path string     `json:"path"`
	Op   ResourceOp `json:"op"`
}

// ToolSourceState carries typed per-step runtime context to dynamic ToolSources.
type ToolSourceState struct {
	Step      int
	SessionID string
	Store     SessionStore   // active run's SessionStore (ephemeral during NoPersist runs)
	Meta      map[string]any // caller-supplied RunInput.Meta (read-only view)
}

// ToolDispatchRequest carries step context for executing a tool call batch.
type ToolDispatchRequest struct {
	SessionID      string
	Step           int
	Calls          []ToolCall
	Tools          map[string]Tool
	MaxConcurrency int
	Timeout        time.Duration
	Permission     PermissionChecker
	Approver       Approver
	Interceptors   []ToolInterceptor
	HasInterrupt   func() bool
	Emit           func(Event)
	AddSubUsage    func(Usage)
	BudgetExceeded func() bool
}

// ToolResumeRequest carries checkpoint state for resuming a suspended tool batch.
type ToolResumeRequest struct {
	Dispatch       ToolDispatchRequest
	Checkpoint     *SuspendCheckpoint
	Input          ResumeInput
	AssistantCalls []ToolCall
}

// ToolBatchOutcome is the factual handoff from ToolDispatcher back into the
// runtime state machine's phaseSettleTools.
type ToolBatchOutcome struct {
	Calls  []ToolCall
	Blocks []ContentBlock
	Stats  ToolBatchStats
}

// ToolBatchStats captures factual execution metrics for one completed tool batch.
type ToolBatchStats struct {
	Calls        int
	Errors       int
	ParallelUsed int
}

// ToolSuspendSignal captures the exact mid-batch boundary when a tool or
// approver triggers Suspend so the runtime can persist a SuspendCheckpoint.
type ToolSuspendSignal struct {
	Kind          SuspendKind
	Call          ToolCall
	Err           *SuspendError
	Completed     []ToolResult
	Remaining     []ToolCall
	OriginalOrder []string
	ParallelUsed  int
}

// ToolExecutionHooks attaches per-invocation parent hooks to a tool's context
// so delegated tools (such as sub-agents) inherit event forwarding and live
// token budget accounting.
type ToolExecutionHooks struct {
	SessionID      string
	Step           int
	ToolCallID     string
	ToolName       string
	Emit           func(Event)
	AddSubUsage    func(Usage)
	BudgetExceeded func() bool
}

// --- Permission & Approval ---

type PermissionChecker interface {
	Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)
}

type PermissionCheckerFunc func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)

func (f PermissionCheckerFunc) Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
	return f(ctx, call, spec)
}

type Approver interface {
	Approve(ctx context.Context, call ToolCall, reason string) (bool, error)
}

type ApproverFunc func(ctx context.Context, call ToolCall, reason string) (bool, error)

func (f ApproverFunc) Approve(ctx context.Context, call ToolCall, reason string) (bool, error) {
	return f(ctx, call, reason)
}

type PermissionAction string

const (
	// PermissionPass indicates a layered PermissionChecker has no opinion and
	// delegates evaluation to the next checker in a composed chain.
	PermissionPass  PermissionAction = ""
	PermissionAllow PermissionAction = "allow"
	PermissionDeny  PermissionAction = "deny"
	PermissionAsk   PermissionAction = "ask"
)

type PermissionDecision struct {
	Action PermissionAction
	Reason string
}

// UserRejectionError may be returned by an Approver when the user explicitly denies
// a tool call with guidance/feedback. Unlike arbitrary approver errors, it is surfaced
// back to the model as a non-fatal tool error so the agent can adjust its plan.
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

// AsUserRejectionError extracts a *UserRejectionError from err when present.
func AsUserRejectionError(err error) (*UserRejectionError, bool) {
	var rej *UserRejectionError
	if errors.As(err, &rej) {
		return rej, true
	}
	return nil, false
}

// --- Loop Governance ---

// LoopPolicy is the unified loop governance subsystem port plugged into the three
// explicit policy injection points of loop.run:
//   - BeforeStep        (phasePlan):        stop guards, wrap-up conversion, notices, adaptive compute
//   - AfterToolBatch    (phaseSettleTools): observe batch outcomes, repeat-fail detection, soft-intervention
//   - OnFinishCandidate (phaseCheckFinish): allow exit or continue loop (e.g. verification gate)
type LoopPolicy interface {
	BeforeStep(ctx context.Context, snap LoopSnapshot, ctrl LoopControl, plan *StepPlan) (StopReason, bool)
	AfterToolBatch(ctx context.Context, snap LoopSnapshot, ctrl LoopControl, out ToolBatchOutcome) (StopReason, bool)
	OnFinishCandidate(ctx context.Context, snap LoopSnapshot, ctrl LoopControl) (continueLoop bool, err error)
}

// StepMode distinguishes normal reasoning steps from terminal tool-less wrap-up steps.
type StepMode int

const (
	StepModeNormal StepMode = iota
	StepModeWrapUp
)

// StepPlan declares how one phaseCallModel execution should run.
// LoopPolicy.BeforeStep hooks may inspect or adjust the plan (reminders, tools,
// wrap-up mode, or per-step model/reasoning selection).
type StepPlan struct {
	Mode                  StepMode
	Model                 string
	Reasoning             ReasoningEffort
	DisableTools          bool
	SkipCompact           bool
	SkipHostStepReminders bool
	BestEffort            bool
	TerminalStop          StopReason
	Reminders             []string
}

// NormalStepPlan constructs a default normal-step plan for model and reasoning.
func NormalStepPlan(model string, reasoning ReasoningEffort) StepPlan {
	return StepPlan{
		Mode:      StepModeNormal,
		Model:     model,
		Reasoning: reasoning,
	}
}

// WrapUpStepPlan constructs a terminal tool-less wrap-up plan.
func WrapUpStepPlan(model string, reasoning ReasoningEffort, terminalStop StopReason) StepPlan {
	return StepPlan{
		Mode:                  StepModeWrapUp,
		Model:                 model,
		Reasoning:             reasoning,
		DisableTools:          true,
		SkipCompact:           true,
		SkipHostStepReminders: true,
		BestEffort:            true,
		TerminalStop:          terminalStop,
	}
}

// RunBudgets is the immutable per-Agent execution budget snapshot reported by
// registered LoopPolicies and tool concurrency configuration.
type RunBudgets struct {
	MaxSteps           int
	MaxTotalTokens     int
	MaxDuration        time.Duration
	RepeatFailLimit    int
	MaxToolConcurrency int
}

// LoopProgress holds mutable per-run progress tracked across steps and
// checkpointed across Suspend/Resume.
type LoopProgress struct {
	Steps                 int
	TotalUsage            Usage
	ConsecutiveToolErrors int
	LastFailSig           string
	RepeatFailCount       int
	LastBatch             ToolBatchStats
}

func (p *LoopProgress) ResetErrorCounters() {
	p.ConsecutiveToolErrors = 0
	p.LastFailSig = ""
	p.RepeatFailCount = 0
}

func (p *LoopProgress) ClearLastBatch() {
	p.LastBatch = ToolBatchStats{}
}

// LoopSnapshot is a read-only view of the active loop state passed to LoopPolicy hooks.
type LoopSnapshot struct {
	SessionID              string
	Mode                   StepMode
	Step                   int
	Budgets                RunBudgets
	Elapsed                time.Duration
	TotalUsage             Usage
	ConsecutiveToolErrors  int
	RepeatFailCount        int
	LastBatch              ToolBatchStats
	LastAssistant          Message
	Records                []Record
	SubAgent               bool
	SubAgentBudgetExceeded bool
	Meta                   map[string]any
}

// LoopControl exposes narrow state-mutation hooks to LoopPolicy implementations.
type LoopControl struct {
	Progress *LoopProgress
	Emit     func(Event)
}
