package runtime

import "context"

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
// of Agent.Run. Its output is reused across every step of that run without
// invalidating StaticPrefix or persisted history prompt caches.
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
// before one model call. Return "" when silent.
type StepReminder interface {
	Remind(ctx context.Context, state StepState) (string, error)
}

type StepReminderFunc func(ctx context.Context, state StepState) (string, error)

func (f StepReminderFunc) Remind(ctx context.Context, state StepState) (string, error) {
	return f(ctx, state)
}
