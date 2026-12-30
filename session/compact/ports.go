package compact

import (
	"context"
	"time"

	"github.com/skoowoo/axle/runtime"
)

const (
	// DefaultOutputReserveTokens is the default output headroom subtracted from
	// ContextWindow when computing effective compaction thresholds if MaxTokens is unset.
	DefaultOutputReserveTokens = 16_384
)

// --- Ports ---

// HistoryView projects linear session records into LLM messages.
type HistoryView interface {
	Messages(ctx context.Context, records []runtime.Record) ([]runtime.Message, error)
}

type HistoryViewFunc func(ctx context.Context, records []runtime.Record) ([]runtime.Message, error)

func (f HistoryViewFunc) Messages(ctx context.Context, records []runtime.Record) ([]runtime.Message, error) {
	return f(ctx, records)
}

// TokenEstimator estimates prompt token count for compaction decisions and telemetry.
type TokenEstimator interface {
	Estimate(system runtime.SystemPrompt, messages []runtime.Message, last runtime.Usage) int
}

type TokenEstimatorFunc func(system runtime.SystemPrompt, messages []runtime.Message, last runtime.Usage) int

func (f TokenEstimatorFunc) Estimate(system runtime.SystemPrompt, messages []runtime.Message, last runtime.Usage) int {
	return f(system, messages, last)
}

// Trigger decides whether a session should compact now.
type Trigger interface {
	ShouldCompact(ctx context.Context, state State) (bool, string)
}

type TriggerFunc func(ctx context.Context, state State) (bool, string)

func (f TriggerFunc) ShouldCompact(ctx context.Context, state State) (bool, string) {
	return f(ctx, state)
}

// Compactor produces a rolling summary checkpoint from a compaction State.
type Compactor interface {
	Compact(ctx context.Context, state State) (Output, error)
}

type CompactorFunc func(ctx context.Context, state State) (Output, error)

func (f CompactorFunc) Compact(ctx context.Context, state State) (Output, error) {
	return f(ctx, state)
}

// --- Supporting Types & Defaults ---

// State carries context window, token estimates, idle duration, and live prefix
// information to compaction Triggers and Compactors.
type State struct {
	SessionID             string
	Model                 string
	ContextWindow         int
	ReservedOutput        int
	EstimatedTokens       int
	LastUsage             runtime.Usage
	Records               []runtime.Record
	StepsSinceLastCompact int
	// IdleDuration is the elapsed time since the latest message or checkpoint
	// recorded in this session (zero when no prior timestamp exists).
	IdleDuration time.Duration
	Meta         map[string]any
	// System, Tools, and ProjectedMessages capture the live request prefix when
	// compacting within-window so same-model compactors can reuse warm prompt caches.
	// ProjectedMessages is nil during context-overflow compaction.
	System            runtime.SystemPrompt
	Tools             []runtime.ToolSpec
	ProjectedMessages []runtime.Message
	// Stream routes compaction model calls through the Agent's active LLMProvider,
	// ModelInterceptors, and RetryPolicy.
	Stream runtime.StreamFunc
}

// EffectiveWindow returns the usable input context window after subtracting
// ReservedOutput headroom (or 0 when ContextWindow is unknown). If a direct
// caller supplies ReservedOutput >= ContextWindow, it defensively clamps to
// ContextWindow/2 so ratio triggers remain well-defined.
func (s State) EffectiveWindow() int {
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

// Output is the result returned by a Compactor.
type Output struct {
	Summary string
	Usage   *runtime.Usage
	Meta    map[string]any
}

// DefaultTokenEstimator estimates prompt token count from static prefix, messages,
// images, and the provider's most recent reported prompt token usage.
func DefaultTokenEstimator(sys runtime.SystemPrompt, msgs []runtime.Message, last runtime.Usage) int {
	tokens := runtime.EstimateTextTokens(sys.StaticPrefix)
	for _, m := range msgs {
		for _, b := range m.Blocks {
			tokens += runtime.EstimateTextTokens(b.Text) + runtime.EstimateTextTokens(b.Thought)
			if b.ToolCall != nil {
				tokens += runtime.EstimateTextTokens(b.ToolCall.Name) + len(b.ToolCall.Input)/4 + 8
			}
			if b.ToolResult != nil {
				if len(b.ToolResult.Blocks) > 0 {
					for _, tb := range b.ToolResult.Blocks {
						tokens += runtime.EstimateTextTokens(tb.Text)
						if tb.Type == runtime.BlockImage {
							tokens += 1000
						}
					}
				} else {
					tokens += runtime.EstimateTextTokens(b.ToolResult.Content)
				}
			}
			if b.Type == runtime.BlockImage {
				tokens += 1000
			}
		}
	}
	if prompt := last.PromptTokens(); prompt > tokens {
		return prompt
	}
	return tokens
}
