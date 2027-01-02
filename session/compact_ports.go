package session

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
	ShouldCompact(ctx context.Context, state CompactState) (bool, string)
}

type TriggerFunc func(ctx context.Context, state CompactState) (bool, string)

func (f TriggerFunc) ShouldCompact(ctx context.Context, state CompactState) (bool, string) {
	return f(ctx, state)
}

// Compactor produces a rolling summary checkpoint from a compaction State.
type Compactor interface {
	Compact(ctx context.Context, state CompactState) (CompactOutput, error)
}

type CompactorFunc func(ctx context.Context, state CompactState) (CompactOutput, error)

func (f CompactorFunc) Compact(ctx context.Context, state CompactState) (CompactOutput, error) {
	return f(ctx, state)
}

// EpisodeStatus describes whether a conversation episode is still active or finished.
type EpisodeStatus string

const (
	EpisodeActive    EpisodeStatus = "active"
	EpisodeCompleted EpisodeStatus = "completed"
	EpisodeParked    EpisodeStatus = "parked"
)

// Episode describes one contiguous user-turn-aligned segment of the active
// conversation window along with deterministic metrics computed over its records.
type Episode struct {
	Title         string        `json:"title"`
	Status        EpisodeStatus `json:"status"`
	StartRecordID string        `json:"startRecordId"`
	EndRecordID   string        `json:"endRecordId"`
	StartSeq      int64         `json:"startSeq,omitempty"`
	EndSeq        int64         `json:"endSeq,omitempty"`
	Tokens        int           `json:"tokens"`
	MessageCount  int           `json:"messageCount"`
	UserTurns     int           `json:"userTurns"`
	ToolCalls     int           `json:"toolCalls"`
	StartedAt     time.Time     `json:"startedAt,omitempty"`
	EndedAt       time.Time     `json:"endedAt,omitempty"`
}

// EpisodeSegmenter analyzes active conversation history into contiguous episodes.
type EpisodeSegmenter interface {
	Segment(ctx context.Context, state CompactState) ([]Episode, *runtime.Usage, error)
}

type EpisodeSegmenterFunc func(ctx context.Context, state CompactState) ([]Episode, *runtime.Usage, error)

func (f EpisodeSegmenterFunc) Segment(ctx context.Context, state CompactState) ([]Episode, *runtime.Usage, error) {
	return f(ctx, state)
}

// --- Request & State ---

// CompactRequest carries session compaction context from Service to Engine.
type CompactRequest struct {
	Store          runtime.SessionStore
	SessionID      string
	Step           int
	Model          string
	ModelClient    runtime.Model
	ContextWindow  int
	MaxTokens      int
	System         runtime.SystemPrompt
	Tools          []runtime.ToolSpec
	Records        []runtime.Record
	LastUsage      runtime.Usage
	Meta           map[string]any
	KeepFrom       string
	SameModel      bool
	AllowAsync     bool
	AcquireLock    func(ctx context.Context, sessionID string) (func(), error)
	TryAcquireLock func(sessionID string) (func(), bool)
}

// CompactState carries context window, token estimates, idle duration, live
// prefix, and optional episode boundary details to Triggers, Segmenters, and
// Compactors.
type CompactState struct {
	SessionID             string
	Model                 string
	ModelClient           runtime.Model
	ContextWindow         int
	ReservedOutput        int
	EstimatedTokens       int
	LastUsage             runtime.Usage
	Records               []runtime.Record
	StepsSinceLastCompact int
	IdleDuration          time.Duration
	Meta                  map[string]any
	System                runtime.SystemPrompt
	Tools                 []runtime.ToolSpec
	ProjectedMessages     []runtime.Message
	KeepFrom              string
	KeepFromRole          runtime.Role
	KeepFromPreview       string
	CompactedEpisodes     []Episode
	PreservedEpisodes     []Episode
}

// EffectiveWindow returns the usable input context window after subtracting
// ReservedOutput headroom (or 0 when ContextWindow is unknown).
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

// CompactOutput is the result returned by a Compactor.
type CompactOutput struct {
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
