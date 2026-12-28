package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type ModelInfo struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Label         string `json:"label"`
	ContextWindow int    `json:"contextWindow,omitempty"`
	Vision        bool   `json:"vision,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	ReadOnly    bool            `json:"readOnly,omitempty"`
	Meta        map[string]any  `json:"meta,omitempty"`
}

// SystemPrompt separates stable cacheable prefix from per-turn dynamic suffix.
type SystemPrompt struct {
	StaticPrefix  string
	DynamicSuffix string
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

type Provider interface {
	ID() string
	Stream(ctx context.Context, req ModelRequest) (ModelStream, error)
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

type HistoryView interface {
	Project(ctx context.Context, records []Record) ([]Message, error)
}

type HistoryViewFunc func(ctx context.Context, records []Record) ([]Message, error)

func (f HistoryViewFunc) Project(ctx context.Context, records []Record) ([]Message, error) {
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
	EstimatedTokens       int
	LastUsage             Usage
	Records               []Record
	StepsSinceLastCompact int
	Meta                  map[string]any
	// Stream routes compaction model calls through the Agent's active Provider,
	// ModelInterceptors, and RetryPolicy (populated automatically by Agent).
	Stream StreamFunc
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

// Reserved runtime metadata keys injected into step metadata passed to ToolSource.Tools
// or attached to ToolSpec.Meta for runtime capability classification.
const (
	MetaKeySessionID           = "axle.session_id"
	MetaKeyHasSkills           = "axle.has_skills"
	MetaKeyHasCompactedHistory = "axle.has_compacted_history"
	MetaKeySubAgent            = "subagent"
	MetaKeyInteractive         = "interactive"
)

// IsSubAgentTool reports whether spec declares a sub-agent delegation tool.
func IsSubAgentTool(spec ToolSpec) bool {
	if spec.Meta == nil {
		return false
	}
	v, _ := spec.Meta[MetaKeySubAgent].(bool)
	return v
}

// IsInteractiveTool reports whether spec declares a tool requiring interactive user input
// (such as ask_user) that must not be exposed inside autonomous sub-agents.
func IsInteractiveTool(spec ToolSpec) bool {
	if spec.Name == "ask_user" {
		return true
	}
	if spec.Meta == nil {
		return false
	}
	v, _ := spec.Meta[MetaKeyInteractive].(bool)
	return v
}

type ToolSource interface {
	Tools(ctx context.Context, step int, meta map[string]any) ([]Tool, error)
}

type ToolSourceFunc func(ctx context.Context, step int, meta map[string]any) ([]Tool, error)

func (f ToolSourceFunc) Tools(ctx context.Context, step int, meta map[string]any) ([]Tool, error) {
	return f(ctx, step, meta)
}

type ToolExecFunc func(ctx context.Context, call ToolCall) (ToolResult, error)

type ToolInterceptor func(next ToolExecFunc) ToolExecFunc

type OutputTruncator interface {
	Truncate(toolName, output string) string
}

type OutputTruncatorFunc func(toolName, output string) string

func (f OutputTruncatorFunc) Truncate(toolName, output string) string { return f(toolName, output) }

type PermissionAction string

const (
	// PermissionPass indicates a layered PermissionPolicy has no opinion and
	// delegates evaluation to the next policy in a composed chain.
	PermissionPass  PermissionAction = ""
	PermissionAllow PermissionAction = "allow"
	PermissionDeny  PermissionAction = "deny"
	PermissionAsk   PermissionAction = "ask"
)

type PermissionDecision struct {
	Action PermissionAction
	Reason string
}

type PermissionPolicy interface {
	Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)
}

type PermissionPolicyFunc func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)

func (f PermissionPolicyFunc) Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
	return f(ctx, call, spec)
}

// ComposePermissionPolicies layers policies in order. Each policy returning
// PermissionPass (empty Action) falls through to the next; the first concrete
// Allow, Ask, or Deny decision wins. If every policy passes, PermissionAsk is
// returned (failing closed when no Approver is configured).
func ComposePermissionPolicies(policies ...PermissionPolicy) PermissionPolicy {
	var chain []PermissionPolicy
	for _, p := range policies {
		if p != nil {
			chain = append(chain, p)
		}
	}
	return PermissionPolicyFunc(func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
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

type StopState struct {
	Step                  int
	TotalUsage            Usage
	Elapsed               time.Duration
	ConsecutiveToolErrors int
	Meta                  map[string]any
}

type StopCondition interface {
	ShouldStop(ctx context.Context, state StopState) (bool, string)
}

type StopConditionFunc func(ctx context.Context, state StopState) (bool, string)

func (f StopConditionFunc) ShouldStop(ctx context.Context, state StopState) (bool, string) {
	return f(ctx, state)
}

type SessionMeta struct {
	Cwd   string         `json:"cwd,omitempty"`
	Model string         `json:"model,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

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

// SessionForker is an optional SessionStore extension for native session forking.
type SessionForker interface {
	Fork(ctx context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error)
}

// ErrSkillNotFound is returned by SkillReader / SkillResourceLister when a skill
// does not exist in that source (allowing multi-source lookups to try the next source
// without masking resource-level errors such as path traversal or missing files).
var ErrSkillNotFound = errors.New("skill not found")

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

// SkillReader is an optional SkillSource extension that serves SKILL.md and
// companion resources (e.g. references/*, scripts/*) without requiring a local disk read tool.
type SkillReader interface {
	ReadSkill(ctx context.Context, name, relPath string) (string, error)
}

// SkillResourceLister is an optional SkillSource extension that enumerates relative
// companion resource paths inside a skill package (excluding SKILL.md).
type SkillResourceLister interface {
	ListSkillResources(ctx context.Context, name string) ([]string, error)
}

// SkillMetaLookup is an optional SkillSource extension that returns cached metadata
// for a skill by name without rescanning the underlying storage.
type SkillMetaLookup interface {
	LookupSkill(name string) (SkillMeta, bool)
}

type EventSink interface {
	Emit(ev Event)
}

type EventSinkFunc func(ev Event)

func (f EventSinkFunc) Emit(ev Event) { f(ev) }

// RunState carries read-only context passed to RunReminder.Remind once at the
// start of Agent.Run.
type RunState struct {
	SessionID string
	Cwd       string
	Input     []ContentBlock
	Records   []Record
	Meta      map[string]any
}

// RunReminder produces an ephemeral run-wide <system-reminder> once at the start
// of Agent.Run (such as memory/RAG recall or live tenant/ticket context). The
// returned text is automatically reused across every step of that run (and
// preserved across Suspend/Resume), is never persisted to SessionStore, and keeps
// StaticPrefix and prior conversation history prompt caches hot.
type RunReminder interface {
	Remind(ctx context.Context, state RunState) (string, error)
}

type RunReminderFunc func(ctx context.Context, state RunState) (string, error)

func (f RunReminderFunc) Remind(ctx context.Context, state RunState) (string, error) {
	return f(ctx, state)
}

// StepState carries read-only context passed to StepReminder.Remind before each
// individual model call.
type StepState struct {
	SessionID string
	Step      int
	Cwd       string
	Input     []ContentBlock
	Records   []Record
	Meta      map[string]any
}

// StepReminder produces a transient single-step <system-reminder> immediately
// before one model call (such as live status probes or mid-run notices). Its output
// applies ONLY to that single model call and is not automatically carried over to
// subsequent steps; return "" when silent. Use RunInput.Reminder or WithRunReminders
// for run-wide reminders, or Agent.Steer to persist new messages into history.
type StepReminder interface {
	Remind(ctx context.Context, state StepState) (string, error)
}

type StepReminderFunc func(ctx context.Context, state StepState) (string, error)

func (f StepReminderFunc) Remind(ctx context.Context, state StepState) (string, error) {
	return f(ctx, state)
}
