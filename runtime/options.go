package runtime

import (
	"context"
	"time"
)

type Option func(*Agent)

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

func WithCompactTrigger(ct CompactTrigger) Option {
	return func(a *Agent) { a.compactTrigger = ct }
}

func WithCompactor(c Compactor) Option {
	return func(a *Agent) { a.compactor = c }
}

// WithAsyncCompaction enables non-blocking post-run background pre-compaction
// when the configured CompactTrigger fires, while the prompt cache is still warm.
// Call Agent.Close() during shutdown to wait for any in-flight background pre-compaction.
func WithAsyncCompaction(enabled bool) Option {
	return func(a *Agent) { a.live.setAsyncCompaction(enabled) }
}

func WithTools(tools ...Tool) Option {
	return func(a *Agent) { a.staticTools = append(a.staticTools, tools...) }
}

type staticToolSource []Tool

func (s staticToolSource) Tools(context.Context, ToolSourceState) ([]Tool, error) {
	return []Tool(s), nil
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

func WithPermissionChecker(policy PermissionChecker) Option {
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

type maxStepsCondition struct{ n int }

func (c maxStepsCondition) ShouldStop(_ context.Context, s StopState) (bool, StopReason) {
	if c.n > 0 && s.Step >= c.n {
		return true, StopMaxSteps
	}
	return false, ""
}

// MaxSteps returns a StopCondition that stops after n reasoning steps.
func MaxSteps(n int) StopCondition { return maxStepsCondition{n: n} }

type maxTotalTokensCondition struct{ limit int }

func (c maxTotalTokensCondition) ShouldStop(_ context.Context, s StopState) (bool, StopReason) {
	if c.limit > 0 && s.TotalUsage.Total() >= c.limit {
		return true, StopTokenBudget
	}
	return false, ""
}

// MaxTotalTokens returns a StopCondition that stops once cumulative tokens reach limit.
func MaxTotalTokens(limit int) StopCondition { return maxTotalTokensCondition{limit: limit} }

type maxDurationCondition struct{ limit time.Duration }

func (c maxDurationCondition) ShouldStop(_ context.Context, s StopState) (bool, StopReason) {
	if c.limit > 0 && s.Elapsed >= c.limit {
		return true, StopMaxDuration
	}
	return false, ""
}

// MaxDuration returns a StopCondition that stops once elapsed wall-clock time reaches limit.
func MaxDuration(limit time.Duration) StopCondition { return maxDurationCondition{limit: limit} }

type repeatFailCondition struct{ n int }

func (c repeatFailCondition) ShouldStop(_ context.Context, s StopState) (bool, StopReason) {
	if c.n > 0 && s.RepeatFailCount >= c.n {
		return true, StopRepeatFail
	}
	return false, ""
}

// RepeatFailLimit returns a StopCondition that stops once the exact same failing tool
// call has repeated n consecutive times.
func RepeatFailLimit(n int) StopCondition { return repeatFailCondition{n: n} }

// DefaultStopConditions returns Axle's default per-run termination guards
// (MaxSteps(DefaultMaxSteps) and RepeatFailLimit(DefaultRepeatFailLimit)).
// Callers configuring Stop.StopConditions or WithExclusiveStopConditions can
// append custom guards such as MaxDuration or MaxTotalTokens onto this slice.
func DefaultStopConditions() []StopCondition {
	return []StopCondition{
		MaxSteps(DefaultMaxSteps),
		RepeatFailLimit(DefaultRepeatFailLimit),
	}
}

// StepBudget returns the tightest MaxSteps limit found in conds, or 0 when none is set.
func StepBudget(conds []StopCondition) int {
	budget := 0
	walkStopConditions(conds, func(c StopCondition) {
		if ms, ok := c.(maxStepsCondition); ok && ms.n > 0 {
			if budget == 0 || ms.n < budget {
				budget = ms.n
			}
		}
	})
	return budget
}

func tokenBudget(conds []StopCondition) int {
	budget := 0
	walkStopConditions(conds, func(c StopCondition) {
		if mt, ok := c.(maxTotalTokensCondition); ok && mt.limit > 0 {
			if budget == 0 || mt.limit < budget {
				budget = mt.limit
			}
		}
	})
	return budget
}

func repeatFailBudget(conds []StopCondition) int {
	budget := 0
	walkStopConditions(conds, func(c StopCondition) {
		if rf, ok := c.(repeatFailCondition); ok && rf.n > 0 {
			if budget == 0 || rf.n < budget {
				budget = rf.n
			}
		}
	})
	return budget
}

func durationBudget(conds []StopCondition) time.Duration {
	var budget time.Duration
	walkStopConditions(conds, func(c StopCondition) {
		if md, ok := c.(maxDurationCondition); ok && md.limit > 0 {
			if budget == 0 || md.limit < budget {
				budget = md.limit
			}
		}
	})
	return budget
}

func walkStopConditions(conds []StopCondition, fn func(StopCondition)) {
	for _, c := range conds {
		if c == nil {
			continue
		}
		if comp, ok := c.(composedStopCondition); ok {
			walkStopConditions(comp.conds, fn)
			continue
		}
		fn(c)
	}
}

type composedStopCondition struct {
	conds []StopCondition
}

func (c composedStopCondition) ShouldStop(ctx context.Context, s StopState) (bool, StopReason) {
	for _, sc := range c.conds {
		if sc == nil {
			continue
		}
		if stop, reason := sc.ShouldStop(ctx, s); stop {
			return true, reason
		}
	}
	return false, ""
}

// ComposeStopConditions combines multiple StopConditions, stopping when the first one triggers.
func ComposeStopConditions(conds ...StopCondition) StopCondition {
	var list []StopCondition
	for _, c := range conds {
		if c != nil {
			list = append(list, c)
		}
	}
	return composedStopCondition{conds: list}
}

// WithExclusiveStopConditions replaces the default MaxSteps/RepeatFailLimit/MaxTotalTokens
// guards with conds. An empty list disables all built-in stop guards.
func WithExclusiveStopConditions(conds ...StopCondition) Option {
	return func(a *Agent) {
		a.stopOwned = true
		var list []StopCondition
		for _, sc := range conds {
			if sc != nil {
				list = append(list, sc)
			}
		}
		if len(list) == 0 {
			a.stopCondition = StopConditionFunc(func(context.Context, StopState) (bool, StopReason) { return false, "" })
		} else {
			a.stopCondition = ComposeStopConditions(list...)
		}
	}
}

// WithMaxSteps sets the per-run step limit (default 64; 0 keeps the default; negative disables).
func WithMaxSteps(n int) Option {
	return func(a *Agent) {
		if n < 0 {
			a.budgets.maxSteps = 0
			return
		}
		if n > 0 {
			a.budgets.maxSteps = n
		}
	}
}

// WithMaxTotalTokens sets a cumulative token budget StopCondition (0 keeps unset; negative disables).
// The limit is also enforced live across any sub-agents invoked during a run.
func WithMaxTotalTokens(limit int) Option {
	return func(a *Agent) {
		if limit < 0 {
			a.budgets.maxTotalTokens = 0
			return
		}
		if limit > 0 {
			a.budgets.maxTotalTokens = limit
		}
	}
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

// WithMaxToolConcurrency bounds how many read-only tools execute concurrently in one step (default 8).
func WithMaxToolConcurrency(n int) Option {
	return func(a *Agent) {
		if n > 0 {
			a.budgets.maxToolConcurrency = n
		}
	}
}

// WithRepeatFailLimit stops a run if the exact same failing tool call repeats n consecutive times
// (default 3; 0 keeps the default; negative disables repeat-fail detection).
func WithRepeatFailLimit(n int) Option {
	return func(a *Agent) {
		if n < 0 {
			a.budgets.repeatFailLimit = 0
			return
		}
		if n > 0 {
			a.budgets.repeatFailLimit = n
		}
	}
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
