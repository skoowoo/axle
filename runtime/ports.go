// Package runtime is Axle's zero-dependency microkernel and shared ABI.
// It owns the stateless conversation protocol loop (Run), narrow kernel ports
// (Model, Conversation, ToolRunner, Policy, Inbox), and shared data types
// (messages, tool calls/results, events, session records, and policy decisions)
// with zero OS, UI, JSON-schema, or third-party dependencies.
package runtime

import (
	"context"
	"time"
)

// --- Kernel Ports ---

// Conversation is the minimal per-run dialogue history port.
// Bare-metal callers only need Messages and Append; full session engines
// optionally also satisfy Compactor and Checkpointer.
type Conversation interface {
	Messages(ctx context.Context) ([]Message, error)
	Append(ctx context.Context, msgs ...Message) error
}

// Compactor is an optional Conversation capability for threshold pre-compaction,
// reactive context-overflow shrinking, and cache-warm prefix tracking.
type Compactor interface {
	MaybeCompact(ctx context.Context, lastUsage Usage) (Usage, error)
	Shrink(ctx context.Context, reason string) (shrank bool, usage Usage, err error)
	ObserveStep(sys SystemPrompt, tools []ToolSpec, usage Usage)
}

// Checkpointer is an optional Conversation capability for cross-process
// mid-batch tool suspension and resume.
type Checkpointer interface {
	Pending() *PendingBatch
	Suspend(ctx context.Context, batch PendingBatch) error
	ResolvePending(ctx context.Context, token string, meta map[string]any) error
}

// ToolRunner resolves step tool specs and executes (or resumes) tool batches.
// Parallel waves, write barriers, permissions, approvals, timeouts, truncation,
// and mid-batch suspension live inside the ToolRunner implementation.
type ToolRunner interface {
	Specs(ctx context.Context, step int) ([]ToolSpec, error)
	RunBatch(ctx context.Context, step int, assistantMsgID string, calls []ToolCall) (BatchResult, error)
}

// BatchResumer is an optional ToolRunner capability for resuming a suspended batch.
type BatchResumer interface {
	ResumeBatch(ctx context.Context, step int, pending *PendingBatch, decision ResumeDecision, assistantCalls []ToolCall) (BatchResult, error)
}

// SteerMessage pairs a mid-run steering or follow-up message with its typed SteerMode.
type SteerMessage struct {
	Mode    SteerMode
	Message Message
}

// Inbox delivers mid-run steering (interrupt) and follow-up messages.
type Inbox interface {
	DrainInterrupt() []SteerMessage
	DrainOrClose() []SteerMessage
	Close() []SteerMessage
}

// --- Run Inputs, Dependencies & Results ---

// Deps supplies the ports for one runtime.Run invocation.
// Only Model is required; a nil Conversation defaults to an ephemeral in-memory slice.
type Deps struct {
	Model        Model
	Conversation Conversation
	Tools        ToolRunner
	Policy       Policy
	Inbox        Inbox
}

// RunInput carries per-run parameters into runtime.Run.
type RunInput struct {
	RunID          string
	SessionID      string
	Blocks         []ContentBlock
	Model          string
	Reasoning      ReasoningEffort
	MaxTokens      int
	Reminder       string
	ResponseFormat *ResponseFormat
	Resume         *ResumeDecision
	Meta           map[string]any
}

// RunResult summarizes a completed, stopped, or suspended runtime.Run.
type RunResult struct {
	RunID           string
	SessionID       string
	Message         Message
	Steps           int
	TotalUsage      Usage
	LastInputTokens int
	ContextWindow   int
	StopReason      StopReason
	PendingAction   *PendingAction
	Undelivered     []SteerMessage
	Duration        time.Duration
}
