package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// --- Errors & Stop Reasons ---

// ErrorKind classifies provider and runtime failures into stable, product-usable categories.
type ErrorKind string

const (
	ErrKindAuth            ErrorKind = "auth"
	ErrKindRateLimit       ErrorKind = "rate_limit"
	ErrKindContextOverflow ErrorKind = "context_overflow"
	ErrKindBadRequest      ErrorKind = "bad_request"
	ErrKindServer          ErrorKind = "server"
	ErrKindNetwork         ErrorKind = "network"
	ErrKindUnknown         ErrorKind = "unknown"
)

// ClassifiedError is implemented by provider or tool errors to expose structured
// error classification and retryability to callers and EventSinks.
type ClassifiedError interface {
	error
	ErrorKind() ErrorKind
	Retryable() bool
}

// ClassifyError extracts structured ErrorKind and retryability from err.
func ClassifyError(err error) (ErrorKind, bool) {
	if err == nil {
		return "", false
	}
	var ce ClassifiedError
	if errors.As(err, &ce) {
		return ce.ErrorKind(), ce.Retryable()
	}
	var r interface{ Retryable() bool }
	if errors.As(err, &r) {
		return ErrKindUnknown, r.Retryable()
	}
	return ErrKindUnknown, false
}

// IsContextOverflow reports whether err indicates the prompt exceeded the model's context window.
func IsContextOverflow(err error) bool {
	if kind, _ := ClassifyError(err); kind == ErrKindContextOverflow {
		return true
	}
	var ov interface{ IsContextOverflow() bool }
	return errors.As(err, &ov) && ov.IsContextOverflow()
}

// StopReason identifies why a run terminated.
type StopReason string

const (
	StopEndTurn     StopReason = "end_turn"
	StopMaxSteps    StopReason = "max_steps"
	StopMaxTokens   StopReason = "max_tokens"
	StopTokenBudget StopReason = "token_budget"
	StopMaxDuration StopReason = "max_duration"
	StopRepeatFail  StopReason = "repeat_fail"
	StopRefusal     StopReason = "refusal"
	StopSuspended   StopReason = "suspended"
	StopCancelled   StopReason = "cancelled"
	StopError       StopReason = "error"
)

// --- Model Parameters ---

type ReasoningEffort string

const (
	ReasoningNone   ReasoningEffort = "none"
	ReasoningLow    ReasoningEffort = "low"
	ReasoningMedium ReasoningEffort = "medium"
	ReasoningHigh   ReasoningEffort = "high"
	ReasoningMax    ReasoningEffort = "max"

	DefaultReasoning = ReasoningMedium
)

func ReasoningEfforts() []ReasoningEffort {
	return []ReasoningEffort{
		ReasoningNone,
		ReasoningLow,
		ReasoningMedium,
		ReasoningHigh,
		ReasoningMax,
	}
}

func ParseReasoningEffort(s string) (ReasoningEffort, bool) {
	switch ReasoningEffort(strings.ToLower(strings.TrimSpace(s))) {
	case ReasoningNone:
		return ReasoningNone, true
	case ReasoningLow:
		return ReasoningLow, true
	case ReasoningMedium:
		return ReasoningMedium, true
	case ReasoningHigh:
		return ReasoningHigh, true
	case ReasoningMax:
		return ReasoningMax, true
	default:
		return "", false
	}
}

func NormalizeReasoningEffort(r ReasoningEffort) ReasoningEffort {
	if parsed, ok := ParseReasoningEffort(string(r)); ok {
		return parsed
	}
	return DefaultReasoning
}

// ResponseFormat constrains the model's output to a JSON Schema.
type ResponseFormat struct {
	Name   string          `json:"name,omitempty"`
	Schema json.RawMessage `json:"schema,omitempty"`
	Strict bool            `json:"strict,omitempty"`
}

// SystemPrompt is the cache-stable system prefix. Per-run and per-step dynamic
// context is attached separately as an ephemeral tail reminder, never here.
type SystemPrompt struct {
	StaticPrefix string
}

type ModelInfo struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Label         string `json:"label"`
	ContextWindow int    `json:"contextWindow,omitempty"`
	Vision        bool   `json:"vision,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

// --- Model Contracts ---

// Model is the message-level generation port consumed by the runtime microkernel
// and wrapped by composable ModelMiddleware (prompt, reminders, budget, observe, retry).
type Model interface {
	Generate(ctx context.Context, req ModelRequest) (ModelResponse, error)
}

type ModelFunc func(ctx context.Context, req ModelRequest) (ModelResponse, error)

func (f ModelFunc) Generate(ctx context.Context, req ModelRequest) (ModelResponse, error) {
	return f(ctx, req)
}

// ModelMiddleware decorates a Model around message-level Generate calls.
type ModelMiddleware func(next Model) Model

// LLMProvider is the wire-level streaming provider contract implemented by llmprovider.
type LLMProvider interface {
	ID() string
	Stream(ctx context.Context, req ModelRequest) (ModelStream, error)
}

type ModelStream interface {
	Next() (ModelEvent, error) // io.EOF when finished
	Close() error
}

type RetryPolicy interface {
	Decide(attempt int, err error) RetryDecision
}

type RetryPolicyFunc func(attempt int, err error) RetryDecision

func (f RetryPolicyFunc) Decide(attempt int, err error) RetryDecision { return f(attempt, err) }

type RetryDecision struct {
	Retry bool
	Delay time.Duration
}

type ModelRequest struct {
	SessionID         string
	Step              int
	Model             string
	System            SystemPrompt
	Messages          []Message
	Tools             []ToolSpec
	Reasoning         ReasoningEffort
	MaxTokens         int
	ResponseFormat    *ResponseFormat
	Reminder          string // optional ephemeral <system-reminder> tail content
	SkipStepReminders bool   // set during terminal wrap-up turns
	Silent            bool   // suppress delta/usage event emission (e.g. background compaction)
	Meta              map[string]any
}

type ModelResponse struct {
	Message    Message
	Usage      Usage
	StopReason StopReason
	TTFTMs     int64
	System     SystemPrompt // resolved StaticPrefix actually sent to the provider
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
