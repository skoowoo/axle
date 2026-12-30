package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// --- Model & LLM Provider ---

type ModelInfo struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Label         string `json:"label"`
	ContextWindow int    `json:"contextWindow,omitempty"`
	Vision        bool   `json:"vision,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

// SystemPrompt is the cache-stable system prefix. Per-run and per-step dynamic
// context is attached separately as an ephemeral tail reminder, never here.
type SystemPrompt struct {
	StaticPrefix string
}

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

type ModelStream interface {
	Next() (ModelEvent, error) // io.EOF when finished
	Close() error
}

type LLMProvider interface {
	ID() string
	Stream(ctx context.Context, req ModelRequest) (ModelStream, error)
}

// ModelLister is an optional catalog port implemented by providers and routers
// that can enumerate models. The agent loop never calls it.
type ModelLister interface {
	ListModels(ctx context.Context) ([]ModelInfo, error)
}

type StreamFunc func(ctx context.Context, req ModelRequest) (ModelStream, error)

type ModelInterceptor func(next StreamFunc) StreamFunc

type RetryDecision struct {
	Retry bool
	Delay time.Duration
}

type RetryPolicy interface {
	Decide(attempt int, err error) RetryDecision
}

type RetryPolicyFunc func(attempt int, err error) RetryDecision

func (f RetryPolicyFunc) Decide(attempt int, err error) RetryDecision { return f(attempt, err) }

// --- Prompt & Reminders ---

type PromptState struct {
	Cwd                string
	ExtraWritableDirs  []string
	Instructions       string // static identity/business instructions
	ProjectContext     string
	Skills             []SkillMeta
	Tools              []ToolSpec
	MaxToolConcurrency int // max concurrent read-only tool calls per step (0 = omitted)
	Meta               map[string]any
}

type ProjectContextSource interface {
	Load(ctx context.Context, cwd string) string
}

type ProjectContextFunc func(ctx context.Context, cwd string) string

func (f ProjectContextFunc) Load(ctx context.Context, cwd string) string { return f(ctx, cwd) }

type PromptComposer interface {
	Compose(ctx context.Context, state PromptState) (SystemPrompt, error)
}

type PromptComposerFunc func(ctx context.Context, state PromptState) (SystemPrompt, error)

func (f PromptComposerFunc) Compose(ctx context.Context, state PromptState) (SystemPrompt, error) {
	return f(ctx, state)
}

// ReminderState carries read-only context passed to RunReminder and StepReminder.
// Step is 0 for run-wide reminders and the current 1-based step for step reminders.
type ReminderState struct {
	SessionID string
	Step      int
	Cwd       string
	Input     []ContentBlock
	Records   []Record
	Meta      map[string]any
}

// RunReminder produces an ephemeral run-wide <system-reminder> once at the start
// of Agent.Run. Its output is reused across every step of that run without
// invalidating StaticPrefix or persisted history prompt caches.
type RunReminder interface {
	Remind(ctx context.Context, state ReminderState) (string, error)
}

type RunReminderFunc func(ctx context.Context, state ReminderState) (string, error)

func (f RunReminderFunc) Remind(ctx context.Context, state ReminderState) (string, error) {
	return f(ctx, state)
}

// StepReminder produces a transient single-step <system-reminder> immediately
// before one model call. Return "" when silent.
type StepReminder interface {
	Remind(ctx context.Context, state ReminderState) (string, error)
}

type StepReminderFunc func(ctx context.Context, state ReminderState) (string, error)

func (f StepReminderFunc) Remind(ctx context.Context, state ReminderState) (string, error) {
	return f(ctx, state)
}

// --- Tools ---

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

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	ReadOnly    bool            `json:"readOnly,omitempty"`
	Annotations ToolAnnotations `json:"annotations,omitempty"`
	Meta        map[string]any  `json:"meta,omitempty"`
}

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

type Tool interface {
	Spec() ToolSpec
	Execute(ctx context.Context, call ToolCall) (ToolResult, error)
}

// ReadOnlyClassifier is an optional Tool extension that classifies whether a
// specific ToolCall is side-effect-free and safe to run concurrently with other
// read-only calls (for example, a pure read-only bash command).
type ReadOnlyClassifier interface {
	IsReadOnlyCall(ctx context.Context, call ToolCall) bool
}

// ResourceInspector is an optional Tool extension that declares target paths
// touched by a specific ToolCall so permission policies enforce path rules
// without hardcoding tool names or guessing JSON schemas.
type ResourceInspector interface {
	InspectResources(input json.RawMessage) []ResourceAccess
}

// ToolSourceState carries typed per-step runtime context to dynamic ToolSources.
type ToolSourceState struct {
	Step      int
	SessionID string
	Store     SessionStore   // active run's SessionStore (ephemeral during NoPersist runs)
	Meta      map[string]any // caller-supplied RunInput.Meta (read-only view)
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

type OutputTruncator interface {
	Truncate(toolName, output string) string
}

type OutputTruncatorFunc func(toolName, output string) string

func (f OutputTruncatorFunc) Truncate(toolName, output string) string { return f(toolName, output) }

// --- Permissions & Approvals ---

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

type PermissionChecker interface {
	Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)
}

type PermissionCheckerFunc func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)

func (f PermissionCheckerFunc) Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
	return f(ctx, call, spec)
}

// ComposePermissionCheckers layers checkers in order. Each checker returning
// PermissionPass (empty Action) falls through to the next; the first concrete
// Allow, Ask, or Deny decision wins. If every checker passes, PermissionAsk is
// returned (failing closed when no Approver is configured).
func ComposePermissionCheckers(checkers ...PermissionChecker) PermissionChecker {
	var chain []PermissionChecker
	for _, p := range checkers {
		if p != nil {
			chain = append(chain, p)
		}
	}
	return PermissionCheckerFunc(func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
		for _, p := range chain {
			dec, err := p.Evaluate(ctx, call, spec)
			if err != nil {
				return PermissionDecision{}, err
			}
			if dec.Action != PermissionPass {
				return dec, nil
			}
		}
		return PermissionDecision{Action: PermissionAsk, Reason: "no permission policy matched"}, nil
	})
}

type Approver interface {
	Approve(ctx context.Context, call ToolCall, reason string) (bool, error)
}

type ApproverFunc func(ctx context.Context, call ToolCall, reason string) (bool, error)

func (f ApproverFunc) Approve(ctx context.Context, call ToolCall, reason string) (bool, error) {
	return f(ctx, call, reason)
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

// --- Stop Conditions ---

type StopState struct {
	Step                  int
	TotalUsage            Usage
	Elapsed               time.Duration
	ConsecutiveToolErrors int
	RepeatFailCount       int
	Meta                  map[string]any
}

type StopCondition interface {
	ShouldStop(ctx context.Context, state StopState) (bool, StopReason)
}

type StopConditionFunc func(ctx context.Context, state StopState) (bool, StopReason)

func (f StopConditionFunc) ShouldStop(ctx context.Context, state StopState) (bool, StopReason) {
	return f(ctx, state)
}

// --- Session & Compaction ---

type HistoryView interface {
	Messages(ctx context.Context, records []Record) ([]Message, error)
}

type HistoryViewFunc func(ctx context.Context, records []Record) ([]Message, error)

func (f HistoryViewFunc) Messages(ctx context.Context, records []Record) ([]Message, error) {
	return f(ctx, records)
}

type TokenEstimator interface {
	Estimate(system SystemPrompt, messages []Message, last Usage) int
}

type TokenEstimatorFunc func(system SystemPrompt, messages []Message, last Usage) int

func (f TokenEstimatorFunc) Estimate(system SystemPrompt, messages []Message, last Usage) int {
	return f(system, messages, last)
}

type CompactState struct {
	SessionID             string
	Model                 string
	ContextWindow         int
	ReservedOutput        int
	EstimatedTokens       int
	LastUsage             Usage
	Records               []Record
	StepsSinceLastCompact int
	// IdleDuration is the elapsed time since the latest message or checkpoint
	// recorded in this session (zero when no prior timestamp exists). Useful
	// for cache-TTL-aware compaction triggers on long-running sessions.
	IdleDuration time.Duration
	Meta         map[string]any
	// System, Tools, and ProjectedMessages capture the live request prefix when
	// compacting within-window so same-model compactors can reuse warm prompt caches.
	// ProjectedMessages is intentionally left nil during context-overflow compaction.
	System            SystemPrompt
	Tools             []ToolSpec
	ProjectedMessages []Message
	// Stream routes compaction model calls through the Agent's active LLMProvider,
	// ModelInterceptors, and RetryPolicy (populated automatically by Agent).
	Stream StreamFunc
}

// EffectiveWindow returns the usable input context window after subtracting
// ReservedOutput headroom (or 0 when ContextWindow is unknown). If a direct
// caller supplies ReservedOutput >= ContextWindow, it defensively clamps to
// ContextWindow/2 so ratio triggers remain well-defined.
func (s CompactState) EffectiveWindow() int {
	if s.ContextWindow <= 0 {
		return 0
	}
	if s.ReservedOutput <= 0 {
		return s.ContextWindow
	}
	if s.ReservedOutput >= s.ContextWindow {
		return s.ContextWindow / 2
	}
	return s.ContextWindow - s.ReservedOutput
}

type CompactTrigger interface {
	ShouldCompact(ctx context.Context, state CompactState) (bool, string)
}

type CompactTriggerFunc func(ctx context.Context, state CompactState) (bool, string)

func (f CompactTriggerFunc) ShouldCompact(ctx context.Context, state CompactState) (bool, string) {
	return f(ctx, state)
}

type CompactOutput struct {
	Summary string
	Usage   *Usage
	Meta    map[string]any
}

type Compactor interface {
	Compact(ctx context.Context, state CompactState) (CompactOutput, error)
}

type CompactorFunc func(ctx context.Context, state CompactState) (CompactOutput, error)

func (f CompactorFunc) Compact(ctx context.Context, state CompactState) (CompactOutput, error) {
	return f(ctx, state)
}

type SessionMeta struct {
	Cwd   string         `json:"cwd,omitempty"`
	Model string         `json:"model,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

// SessionStore persists and loads session records.
//
// Load returns the active log needed to continue execution: records still stored
// in the live session file, including the latest compaction checkpoint, its
// KeepFrom tail, and any earlier checkpoints retained by the store. Stores that
// rotate older history into archives should also implement SessionHistoryReader
// so History, Fork, recall_history, and replay surfaces can read the complete
// linear timeline.
type SessionStore interface {
	OpenOrCreate(ctx context.Context, sessionID string, meta SessionMeta) (string, error)
	Append(ctx context.Context, sessionID string, rec Record) error
	Load(ctx context.Context, sessionID string) ([]Record, error)
}

// BlobReader is an optional SessionStore extension for hydrating externalized
// large tool outputs or media blobs on demand (e.g. during recall_history).
type BlobReader interface {
	ReadBlob(ref string) ([]byte, error)
}

// BlobPrefixReader is an optional SessionStore extension for reading at most
// maxBytes from an externalized blob without loading large files completely into memory.
type BlobPrefixReader interface {
	ReadBlobPrefix(ref string, maxBytes int) ([]byte, error)
}

// SessionForker is an optional SessionStore extension for native session forking.
type SessionForker interface {
	Fork(ctx context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error)
}

// SessionHistoryReader is an optional SessionStore extension for loading a
// session's complete chronological timeline across all retained archives and the
// active log while keeping SessionStore.Load bounded to the active log.
type SessionHistoryReader interface {
	LoadHistory(ctx context.Context, sessionID string) ([]Record, error)
}

// --- Skills ---

// SkillMeta is the catalog entry injected into the static prompt. Reading
// SKILL.md and companion files belongs to the skill package.
type SkillMeta struct {
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	Path          string            `json:"path,omitempty"`
	Compatibility string            `json:"compatibility,omitempty"`
	AllowedTools  []string          `json:"allowedTools,omitempty"`
	License       string            `json:"license,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

type SkillSource interface {
	List(ctx context.Context) ([]SkillMeta, error)
}

// --- Events & Extensions ---

type EventSink interface {
	Emit(ev Event)
}

type EventSinkFunc func(ev Event)

func (f EventSinkFunc) Emit(ev Event) { f(ev) }

// ExtensionRegistrar is passed to optional Extension modules during harness
// assembly to attach dynamic ToolSources and lifecycle cleanup without pulling
// optional dependencies into the assembly root or making extensions import it.
type ExtensionRegistrar interface {
	Cwd() string
	Sink() EventSink
	AddToolSources(sources ...ToolSource)
	OnClose(fn func() error)
}

// Extension attaches optional external capabilities (such as MCP servers) to a
// harness with automatic cleanup on Close and failure rollback.
type Extension interface {
	Install(ctx context.Context, r ExtensionRegistrar) error
}

// ExtensionFunc adapts a function to Extension.
type ExtensionFunc func(ctx context.Context, r ExtensionRegistrar) error

func (f ExtensionFunc) Install(ctx context.Context, r ExtensionRegistrar) error {
	return f(ctx, r)
}
