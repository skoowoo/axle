package runtime

import (
	"context"
	"maps"
	"time"
)

type Option func(*Agent)

// --- Model ---

func WithLLMProvider(p LLMProvider) Option {
	return func(a *Agent) { a.live.llmProvider = p }
}

func WithModel(model string) Option {
	return func(a *Agent) { a.model = model }
}

func WithContextWindow(tokens int) Option {
	return func(a *Agent) { a.live.contextWindow = tokens }
}

func WithReasoning(effort ReasoningEffort) Option {
	return func(a *Agent) {
		if parsed, ok := ParseReasoningEffort(string(effort)); ok {
			a.reasoning = parsed
		}
	}
}

func WithModelInterceptors(mi ...ModelInterceptor) Option {
	return func(a *Agent) { a.models.interceptors = append(a.models.interceptors, mi...) }
}

func WithRetryPolicy(rp RetryPolicy) Option {
	return func(a *Agent) { a.models.retry = rp }
}

// --- Session ---

// WithSessionStore configures where session records are persisted.
// When omitted, runtime.New defaults to an in-memory EphemeralStore.
func WithSessionStore(store SessionStore) Option {
	return func(a *Agent) { a.sessions = store }
}

// WithSessionEngine configures the session projection and compaction subsystem
// (typically constructed via session/compact.DefaultEngine or compact.NewEngine).
// When omitted, runtime.New defaults to a pass-through engine that projects
// active-window records via ProjectRecords without compaction.
func WithSessionEngine(eng SessionEngine) Option {
	return func(a *Agent) { a.sessionEngine = eng }
}

// WithSessionMeta sets default session header metadata (such as Cwd) recorded
// when opening or forking sessions.
func WithSessionMeta(meta SessionMeta) Option {
	return func(a *Agent) {
		cp := SessionMeta{
			Cwd:   meta.Cwd,
			Model: meta.Model,
		}
		if len(meta.Meta) > 0 {
			cp.Meta = make(map[string]any, len(meta.Meta))
			maps.Copy(cp.Meta, meta.Meta)
		}
		a.sessionMeta = cp
	}
}

// --- Prompt & Reminder ---

func WithPromptComposer(pc PromptComposer) Option {
	return func(a *Agent) { a.promptComposer = pc }
}

// WithRunReminders registers run-wide ephemeral reminder providers invoked once
// at the start of each Agent.Run. Their output is attached as an ephemeral
// <system-reminder> at the tail of every step in that run without invalidating
// StaticPrefix or persisted history prompt caches.
func WithRunReminders(reminders ...Reminder) Option {
	return func(a *Agent) {
		for _, r := range reminders {
			if r != nil {
				a.runReminders = append(a.runReminders, r)
			}
		}
	}
}

// WithStepReminders registers transient single-step reminder providers invoked
// before each individual model call. Their output applies only to that single step
// and is not automatically carried over to subsequent steps.
func WithStepReminders(reminders ...Reminder) Option {
	return func(a *Agent) {
		for _, r := range reminders {
			if r != nil {
				a.stepReminders = append(a.stepReminders, r)
			}
		}
	}
}

// --- Tool & Dispatch ---

// WithToolDispatcher configures the tool execution subsystem
// (typically constructed via tool/dispatch.New).
func WithToolDispatcher(d ToolDispatcher) Option {
	return func(a *Agent) { a.toolDispatcher = d }
}

func WithTools(tools ...Tool) Option {
	return func(a *Agent) { a.staticTools = append(a.staticTools, tools...) }
}

func WithToolSources(sources ...ToolSource) Option {
	return func(a *Agent) {
		for _, ts := range sources {
			if ts != nil {
				a.toolSources = append(a.toolSources, ts)
			}
		}
	}
}

func WithToolInterceptors(ti ...ToolInterceptor) Option {
	return func(a *Agent) { a.toolInterceptors = append(a.toolInterceptors, ti...) }
}

// WithToolTimeout sets a per-tool execution timeout safety net (default 5m; 0 keeps the default; negative disables).
func WithToolTimeout(d time.Duration) Option {
	return func(a *Agent) {
		if d < 0 {
			a.toolTimeout = 0
			return
		}
		if d > 0 {
			a.toolTimeout = d
		}
	}
}

// WithMaxToolConcurrency bounds how many parallel-safe tools execute concurrently in one step (default 8).
func WithMaxToolConcurrency(n int) Option {
	return func(a *Agent) {
		if n > 0 {
			a.budgets.MaxToolConcurrency = n
		}
	}
}

// --- Permission & Approval ---

func WithPermissionChecker(policy PermissionChecker) Option {
	return func(a *Agent) { a.live.permission = policy }
}

func WithApprover(ap Approver) Option {
	return func(a *Agent) { a.approver = ap }
}

// --- Loop Governance ---

// WithLoopPolicies sets the ordered loop governance policy chain plugged into the
// state machine's BeforeStep, AfterToolBatch, and OnFinishCandidate hooks
// (typically policy.DefaultPolicies() or policy.WithGuards(...)). Later calls
// replace earlier policy chains so ordering remains explicit and predictable.
func WithLoopPolicies(policies ...LoopPolicy) Option {
	return func(a *Agent) {
		a.loopPolicies = nil
		for _, p := range policies {
			if p != nil {
				a.loopPolicies = append(a.loopPolicies, p)
			}
		}
	}
}

// --- Events ---

func WithEventSinks(sinks ...EventSink) Option {
	return func(a *Agent) {
		for _, s := range sinks {
			if s != nil {
				a.events.sinks = append(a.events.sinks, s)
			}
		}
	}
}

type staticToolSource []Tool

func (s staticToolSource) Tools(context.Context, ToolSourceState) ([]Tool, error) {
	return []Tool(s), nil
}
