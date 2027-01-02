package runtime

import (
	"context"
	"time"
)

// --- Prompt & Reminder Contracts ---

type PromptComposer interface {
	Compose(ctx context.Context, state PromptState) (SystemPrompt, error)
}

type PromptComposerFunc func(ctx context.Context, state PromptState) (SystemPrompt, error)

func (f PromptComposerFunc) Compose(ctx context.Context, state PromptState) (SystemPrompt, error) {
	return f(ctx, state)
}

type PromptState struct {
	SessionID string
	Tools     []ToolSpec
	Meta      map[string]any
}

// Reminder produces an ephemeral <system-reminder> without modifying
// StaticPrefix or persisted history. Return "" when silent.
type Reminder interface {
	Remind(ctx context.Context, state ReminderState) (string, error)
}

type ReminderFunc func(ctx context.Context, state ReminderState) (string, error)

func (f ReminderFunc) Remind(ctx context.Context, state ReminderState) (string, error) {
	return f(ctx, state)
}

type ReminderState struct {
	SessionID string
	Step      int
	Input     []ContentBlock
	Meta      map[string]any
}

// --- Loop Policy Contracts ---

// StepState is the read-only execution state passed to Policy hooks.
type StepState struct {
	SessionID     string
	Step          int
	Elapsed       time.Duration
	TotalUsage    Usage
	LastBatch     BatchStats
	LastAssistant Message
	HasHistory    bool
	Meta          map[string]any
}

// DecisionAction tells the runtime microkernel how to proceed at a policy hook.
type DecisionAction int

const (
	DecisionContinue  DecisionAction = iota
	DecisionStop                     // stop loop immediately with StopReason
	DecisionFinalTurn                // execute one final tool-less model turn, then stop with StopReason
)

// Decision is the typed control directive returned by a Policy.
type Decision struct {
	Action     DecisionAction
	StopReason StopReason
	Model      string          // optional per-step model override
	Reasoning  ReasoningEffort // optional per-step reasoning override
	Reminder   string          // optional ephemeral notice appended to step reminder
}

// Policy governs loop termination, budgets, repeat-failure stops, and wrap-up turns.
type Policy interface {
	BeforeModel(ctx context.Context, st StepState) Decision
	AfterTools(ctx context.Context, st StepState, calls []ToolCall, blocks []ContentBlock) Decision
	OnFinish(ctx context.Context, st StepState) (continueLoop bool, err error)
	OnInput(ctx context.Context)
}

// PolicyCloner is optionally implemented by stateful Policies (such as RepeatFail)
// so concurrent runs each receive an isolated per-run policy state.
type PolicyCloner interface {
	ClonePolicy() Policy
}
