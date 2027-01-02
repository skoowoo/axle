package runtime

import (
	"context"
	"maps"
	"sync"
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

// --- Run Context Propagation ---

// RunInfo exposes immutable per-invocation metadata via RunInfoFromContext.
type RunInfo struct {
	RunID     string
	SessionID string
	Meta      map[string]any
}

type runCtxKey struct{}

type runCtxState struct {
	info   RunInfo
	sink   EventSink
	emitMu sync.Mutex
}

// WithRunContext attaches RunInfo and an ordered per-run EventSink onto ctx.
// All runtime.Emit calls sharing this context serialize through one mutex so
// concurrent tool waves never interleave events out of order.
func WithRunContext(ctx context.Context, info RunInfo, sink EventSink) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var metaCopy map[string]any
	if len(info.Meta) > 0 {
		metaCopy = make(map[string]any, len(info.Meta))
		maps.Copy(metaCopy, info.Meta)
	}
	return context.WithValue(ctx, runCtxKey{}, &runCtxState{
		info: RunInfo{
			RunID:     info.RunID,
			SessionID: info.SessionID,
			Meta:      metaCopy,
		},
		sink: sink,
	})
}

// RunInfoFromContext returns the active RunInfo when running inside a run context.
func RunInfoFromContext(ctx context.Context) (RunInfo, bool) {
	st := runStateFrom(ctx)
	if st == nil {
		return RunInfo{}, false
	}
	var metaCopy map[string]any
	if len(st.info.Meta) > 0 {
		metaCopy = make(map[string]any, len(st.info.Meta))
		maps.Copy(metaCopy, st.info.Meta)
	}
	return RunInfo{
		RunID:     st.info.RunID,
		SessionID: st.info.SessionID,
		Meta:      metaCopy,
	}, true
}

// EventSinkFromContext returns the active serialized EventSink on ctx (or nil).
func EventSinkFromContext(ctx context.Context) EventSink {
	st := runStateFrom(ctx)
	if st == nil || st.sink == nil {
		return nil
	}
	return EventSinkFunc(func(ev Event) {
		Emit(ctx, ev)
	})
}

// Emit delivers ev to the active EventSink bound to ctx, automatically filling
// RunID and SessionID when unset and cloning Meta.
func Emit(ctx context.Context, ev Event) {
	st := runStateFrom(ctx)
	if st == nil || st.sink == nil {
		return
	}
	if ev.RunID == "" {
		ev.RunID = st.info.RunID
	}
	if ev.SessionID == "" {
		ev.SessionID = st.info.SessionID
	}
	if len(ev.Meta) > 0 {
		cp := make(map[string]any, len(ev.Meta))
		maps.Copy(cp, ev.Meta)
		ev.Meta = cp
	}
	// Serialize event delivery per run; sinks must not re-enter runtime.Emit on the same ctx.
	st.emitMu.Lock()
	defer st.emitMu.Unlock()
	st.sink.Emit(ev)
}

func runStateFrom(ctx context.Context) *runCtxState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(runCtxKey{}).(*runCtxState)
	return st
}
