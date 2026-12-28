package runtime

import (
	"context"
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
