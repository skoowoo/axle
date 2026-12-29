package runtime

import (
	"context"
	"time"
)

type Option func(*Agent)

func WithProvider(p Provider) Option {
	return func(a *Agent) { a.live.provider = p }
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

func WithMaxTokens(n int) Option {
	return func(a *Agent) { a.maxTokens = n }
}

func WithCwd(cwd string) Option {
	return func(a *Agent) { a.cwd = cwd }
}

func WithExtraWritableDirs(dirs ...string) Option {
	return func(a *Agent) { a.extraWritableDirs = append([]string(nil), dirs...) }
}

func WithReadOnlyDirs(dirs ...string) Option {
	return func(a *Agent) { a.readOnlyDirs = append([]string(nil), dirs...) }
}

// WithInstructions sets the static identity/business instructions in StaticPrefix
// (replaces DefaultBaseInstructions). Pass an empty string to omit this section.
func WithInstructions(s string) Option {
	return func(a *Agent) { a.instructions = s }
}

func WithRetryPolicy(rp RetryPolicy) Option {
	return func(a *Agent) { a.retry = rp }
}

func WithModelInterceptors(mi ...ModelInterceptor) Option {
	return func(a *Agent) { a.modelInterceptors = append(a.modelInterceptors, mi...) }
}

func WithPromptComposer(pc PromptComposer) Option {
	return func(a *Agent) { a.promptComposer = pc }
}

// WithProjectContext sets how project context is loaded (nil disables loading).
func WithProjectContext(src ProjectContextSource) Option {
	return func(a *Agent) { a.projectContext = src }
}

func WithHistoryView(hv HistoryView) Option {
	return func(a *Agent) { a.historyView = hv }
}

func WithTokenEstimator(te TokenEstimator) Option {
	return func(a *Agent) { a.tokenEstimator = te }
}

func WithCompactTrigger(ct CompactTrigger) Option {
	return func(a *Agent) { a.compactTrigger = ct }
}

func WithCompactor(c Compactor) Option {
	return func(a *Agent) { a.compactor = c }
}

// WithAsyncCompaction enables non-blocking post-run background pre-compaction
// when estimated session tokens cross DefaultAsyncCompactSoftRatio of the
// effective window while the prompt cache is still warm. Call Agent.Close()
// during shutdown to wait for any in-flight background pre-compaction.
func WithAsyncCompaction(enabled bool) Option {
	return func(a *Agent) { a.asyncCompaction = enabled }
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

func WithOutputTruncator(ot OutputTruncator) Option {
	return func(a *Agent) { a.truncator = ot }
}

func WithPermissionPolicy(policy PermissionPolicy) Option {
	return func(a *Agent) { a.live.permission = policy }
}

func WithApprover(ap Approver) Option {
	return func(a *Agent) { a.approver = ap }
}

// WithStopConditions appends one or more StopConditions (the first to trigger stops the run).
func WithStopConditions(conds ...StopCondition) Option {
	return func(a *Agent) {
		var list []StopCondition
		if a.stopCondition != nil {
			list = append(list, a.stopCondition)
		}
		for _, sc := range conds {
			if sc != nil {
				list = append(list, sc)
			}
		}
		if len(list) > 0 {
			a.stopCondition = ComposeStopConditions(list...)
		}
	}
}

// MaxSteps returns a StopCondition that stops after n reasoning steps.
func MaxSteps(n int) StopCondition {
	return StopConditionFunc(func(_ context.Context, s StopState) (bool, StopReason) {
		if n > 0 && s.Step >= n {
			return true, StopMaxSteps
		}
		return false, ""
	})
}

// MaxTotalTokens returns a StopCondition that stops once cumulative tokens reach limit.
func MaxTotalTokens(limit int) StopCondition {
	return StopConditionFunc(func(_ context.Context, s StopState) (bool, StopReason) {
		if limit > 0 && s.TotalUsage.Total() >= limit {
			return true, StopTokenBudget
		}
		return false, ""
	})
}

// MaxDuration returns a StopCondition that stops once elapsed wall-clock time reaches limit.
func MaxDuration(limit time.Duration) StopCondition {
	return StopConditionFunc(func(_ context.Context, s StopState) (bool, StopReason) {
		if limit > 0 && s.Elapsed >= limit {
			return true, StopMaxDuration
		}
		return false, ""
	})
}

// ComposeStopConditions combines multiple StopConditions, stopping when the first one triggers.
func ComposeStopConditions(conds ...StopCondition) StopCondition {
	return StopConditionFunc(func(ctx context.Context, s StopState) (bool, StopReason) {
		for _, c := range conds {
			if c == nil {
				continue
			}
			if stop, reason := c.ShouldStop(ctx, s); stop {
				return true, reason
			}
		}
		return false, ""
	})
}

// WithMaxSteps sets the per-run step limit (default 64; <= 0 disables the step cap).
func WithMaxSteps(n int) Option {
	return func(a *Agent) { a.maxSteps = n }
}

// WithMaxTotalTokens sets a cumulative token budget StopCondition (<= 0 disables).
// The limit is also enforced live across any sub-agents invoked during a run.
func WithMaxTotalTokens(limit int) Option {
	return func(a *Agent) {
		if limit < 0 {
			limit = 0
		}
		a.maxTotalTokens = limit
	}
}

// WithToolTimeout sets a per-tool execution timeout safety net (default 5m; <= 0 disables).
func WithToolTimeout(d time.Duration) Option {
	return func(a *Agent) { a.toolTimeout = d }
}

// WithMaxToolConcurrency bounds how many read-only tools execute concurrently in one step (default 8).
func WithMaxToolConcurrency(n int) Option {
	return func(a *Agent) {
		if n > 0 {
			a.maxToolConcurrency = n
		}
	}
}

// WithDoomLoopLimit stops a run if the exact same failing tool call repeats n consecutive times
// (default 3; <= 0 disables doom-loop detection).
func WithDoomLoopLimit(n int) Option {
	return func(a *Agent) { a.doomLoopLimit = n }
}

func WithSessionStore(store SessionStore) Option {
	return func(a *Agent) { a.sessions = store }
}

func WithSkillSources(sources ...SkillSource) Option {
	return func(a *Agent) {
		for _, ss := range sources {
			if ss != nil {
				a.skillSources = append(a.skillSources, ss)
			}
		}
	}
}

func WithEventSinks(sinks ...EventSink) Option {
	return func(a *Agent) {
		for _, s := range sinks {
			if s != nil {
				a.sinks = append(a.sinks, s)
			}
		}
	}
}

// WithRunReminders registers run-wide ephemeral reminder providers invoked once
// at the start of each Agent.Run. Their output is attached as an ephemeral
// <system-reminder> at the tail of every step in that run without invalidating
// StaticPrefix or persisted history prompt caches.
func WithRunReminders(reminders ...RunReminder) Option {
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
func WithStepReminders(reminders ...StepReminder) Option {
	return func(a *Agent) {
		for _, r := range reminders {
			if r != nil {
				a.stepReminders = append(a.stepReminders, r)
			}
		}
	}
}
