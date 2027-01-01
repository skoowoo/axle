package runtime

import (
	"context"
	"maps"
)

type EventType string

const (
	EventRunStart     EventType = "run_start"
	EventStepStart    EventType = "step_start"
	EventStepEnd      EventType = "step_end"
	EventTextDelta    EventType = "text_delta"
	EventThoughtDelta EventType = "thought_delta"
	EventToolStart    EventType = "tool_start"
	EventToolEnd      EventType = "tool_end"
	EventCompactStart EventType = "compact_start"
	EventCompactEnd   EventType = "compact_end"
	EventUsage        EventType = "usage"
	EventStatus       EventType = "status"
	EventSteer        EventType = "steer"
	EventSuspended    EventType = "suspended"
	EventSubAgent     EventType = "subagent"
	EventError        EventType = "error"
	EventRunEnd       EventType = "run_end"
)

// CompactInfo carries structured context compaction telemetry on EventCompactEnd.
type CompactInfo struct {
	BeforeTokens int    `json:"beforeTokens,omitempty"`
	AfterTokens  int    `json:"afterTokens,omitempty"`
	KeepFrom     string `json:"keepFrom,omitempty"`
}

// SubAgentEvent wraps a child sub-agent event forwarded to the parent's EventSink.
type SubAgentEvent struct {
	Name       string `json:"name"`
	ToolCallID string `json:"toolCallId,omitempty"`
	Event      Event  `json:"event"`
}

type Event struct {
	Type          EventType      `json:"type"`
	RunID         string         `json:"runId,omitempty"`
	SessionID     string         `json:"sessionId,omitempty"`
	Step          int            `json:"step,omitempty"`
	Delta         string         `json:"delta,omitempty"`
	Status        string         `json:"status,omitempty"`
	Message       *Message       `json:"message,omitempty"`
	ToolCall      *ToolCall      `json:"toolCall,omitempty"`
	ToolResult    *ToolResult    `json:"toolResult,omitempty"`
	PendingAction *PendingAction `json:"pending,omitempty"`
	SubAgent      *SubAgentEvent `json:"subagent,omitempty"`
	Compact       *CompactInfo   `json:"compact,omitempty"`
	Usage         *Usage         `json:"usage,omitempty"`
	DurationMs    int64          `json:"durationMs,omitempty"`
	TTFTMs        int64          `json:"ttftMs,omitempty"`
	Error         string         `json:"error,omitempty"`
	ErrorKind     ErrorKind      `json:"errorKind,omitempty"`
	Retryable     bool           `json:"retryable,omitempty"`
	StopReason    StopReason     `json:"stopReason,omitempty"`
	Meta          map[string]any `json:"meta,omitempty"`
}

type EventSink interface {
	Emit(ev Event)
}

type EventSinkFunc func(ev Event)

func (f EventSinkFunc) Emit(ev Event) { f(ev) }

// eventBus fans each Event out to Agent-level sinks, the per-run sink, and the
// enclosing sub-agent forwarder, serializing emission within a single run.
type eventBus struct {
	sinks []EventSink
}

func (b *eventBus) emit(ctx context.Context, ev Event) {
	rc := runContextFrom(ctx)
	if ev.RunID == "" && rc != nil {
		ev.RunID = rc.runID
	}
	if len(ev.Meta) > 0 {
		cp := make(map[string]any, len(ev.Meta))
		maps.Copy(cp, ev.Meta)
		ev.Meta = cp
	}

	if rc != nil {
		// Serialize events within the same Run (e.g. concurrent read-only tools)
		// without blocking other concurrent sessions on the same Agent.
		rc.emitMu.Lock()
	}
	for _, s := range b.sinks {
		if s != nil {
			s.Emit(ev)
		}
	}
	if rc != nil && rc.sink != nil {
		rc.sink.Emit(ev)
	}
	if rc != nil {
		rc.emitMu.Unlock()
	}

	if scope := subAgentScopeFromContext(ctx); scope != nil && scope.forwardEvent != nil {
		scope.forwardEvent(ev)
	}
}
