package runtime

import (
	"context"
	"time"
)

type Option func(*Agent)

func WithProvider(p Provider) Option {
	return func(e *Agent) { e.provider = p }
}

func WithModel(model string) Option {
	return func(e *Agent) { e.model = model }
}

func WithContextWindow(tokens int) Option {
	return func(e *Agent) { e.contextWindow = tokens }
}

func WithReasoning(effort ReasoningEffort) Option {
	return func(e *Agent) { e.reasoning = effort }
}

func WithMaxTokens(n int) Option {
	return func(e *Agent) { e.maxTokens = n }
}

func WithCwd(cwd string) Option {
	return func(e *Agent) { e.cwd = cwd }
}

func WithExtraAllowedDirs(dirs ...string) Option {
	return func(e *Agent) { e.extraDirs = append([]string(nil), dirs...) }
}

// WithPermissionMode declares the active permission mode (e.g. "readonly", "safe", "bypass")
// in the prompt's <environment> section so the model respects execution boundaries up front.
func WithPermissionMode(mode string) Option {
	return func(e *Agent) { e.permissionMode = mode }
}

// WithInstructions sets the static identity/business instructions in StaticPrefix
// (replaces DefaultBaseInstructions). Pass an empty string to omit this section.
func WithInstructions(s string) Option {
	return func(e *Agent) { e.instructions = s }
}

func WithRetryPolicy(rp RetryPolicy) Option {
	return func(e *Agent) { e.retry = rp }
}

func WithModelInterceptor(mi ...ModelInterceptor) Option {
	return func(e *Agent) { e.modelInterceptors = append(e.modelInterceptors, mi...) }
}

func WithPromptComposer(pc PromptComposer) Option {
	return func(e *Agent) { e.promptComposer = pc }
}

// WithProjectContext overrides how project context (default: AGENTS.md / CLAUDE.md in cwd)
// is loaded. Pass nil to disable automatic disk project-context loading.
func WithProjectContext(src ProjectContextSource) Option {
	return func(e *Agent) {
		e.projectContext = src
		e.projectContextSet = true
	}
}

func WithHistoryView(hv HistoryView) Option {
	return func(e *Agent) { e.historyView = hv }
}

func WithTokenEstimator(te TokenEstimator) Option {
	return func(e *Agent) { e.tokenEstimator = te }
}

func WithCompactTrigger(ct CompactTrigger) Option {
	return func(e *Agent) { e.compactTrigger = ct }
}

func WithCompactor(c Compactor) Option {
	return func(e *Agent) { e.compactor = c }
}

func WithTools(tools ...Tool) Option {
	return func(e *Agent) { e.staticTools = append(e.staticTools, tools...) }
}

func WithToolProvider(tp ToolProvider) Option {
	return func(e *Agent) { e.toolProviders = append(e.toolProviders, tp) }
}

func WithToolInterceptor(ti ...ToolInterceptor) Option {
	return func(e *Agent) { e.toolInterceptors = append(e.toolInterceptors, ti...) }
}

func WithOutputTruncator(ot OutputTruncator) Option {
	return func(e *Agent) { e.truncator = ot }
}

func WithPermissionPolicy(policy PermissionPolicy) Option {
	return func(e *Agent) { e.permission = policy }
}

func WithApprover(a Approver) Option {
	return func(e *Agent) { e.approver = a }
}

// WithStopCondition appends one or more StopConditions (the first to trigger stops the run).
func WithStopCondition(conds ...StopCondition) Option {
	return func(e *Agent) {
		for _, sc := range conds {
			if sc != nil {
				e.stopConditions = append(e.stopConditions, sc)
			}
		}
	}
}

// MaxSteps returns a StopCondition that stops after n reasoning steps.
func MaxSteps(n int) StopCondition {
	return StopConditionFunc(func(_ context.Context, s StopState) (bool, string) {
		if n > 0 && s.Step >= n {
			return true, "max_steps"
		}
		return false, ""
	})
}

// MaxTotalTokens returns a StopCondition that stops once cumulative tokens reach limit.
func MaxTotalTokens(limit int) StopCondition {
	return StopConditionFunc(func(_ context.Context, s StopState) (bool, string) {
		if limit > 0 && s.TotalUsage.Total() >= limit {
			return true, "token_budget"
		}
		return false, ""
	})
}

// MaxDuration returns a StopCondition that stops once elapsed wall-clock time reaches limit.
func MaxDuration(limit time.Duration) StopCondition {
	return StopConditionFunc(func(_ context.Context, s StopState) (bool, string) {
		if limit > 0 && s.Elapsed >= limit {
			return true, "max_duration"
		}
		return false, ""
	})
}

// ComposeStopConditions combines multiple StopConditions, stopping when the first one triggers.
func ComposeStopConditions(conds ...StopCondition) StopCondition {
	return StopConditionFunc(func(ctx context.Context, s StopState) (bool, string) {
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
	return func(e *Agent) { e.maxSteps = n }
}

// WithMaxTotalTokens appends a cumulative token budget StopCondition.
func WithMaxTotalTokens(limit int) Option {
	return WithStopCondition(MaxTotalTokens(limit))
}

// WithToolTimeout sets a per-tool execution timeout safety net (default 5m; <= 0 disables).
func WithToolTimeout(d time.Duration) Option {
	return func(e *Agent) {
		e.toolTimeout = d
		e.toolTimeoutSet = true
	}
}

// WithMaxToolConcurrency bounds how many read-only tools execute concurrently in one step (default 8).
func WithMaxToolConcurrency(n int) Option {
	return func(e *Agent) {
		if n > 0 {
			e.maxToolConcurrency = n
		}
	}
}

// WithDoomLoopLimit stops a run if the exact same failing tool call repeats n consecutive times
// (default 3; <= 0 disables doom-loop detection).
func WithDoomLoopLimit(n int) Option {
	return func(e *Agent) {
		e.doomLoopLimit = n
		e.doomLoopSet = true
	}
}

func WithSessionStore(store SessionStore) Option {
	return func(e *Agent) { e.sessions = store }
}

func WithSkillSource(ss ...SkillSource) Option {
	return func(e *Agent) { e.skillSources = append(e.skillSources, ss...) }
}

func WithEventSink(s EventSink) Option {
	return func(e *Agent) { e.sinks = append(e.sinks, s) }
}

// WithContextProvider registers dynamic context/memory providers whose output is attached
// as an ephemeral <system-reminder> at the tail of each model request without invalidating
// StaticPrefix or prior conversation history prompt caches.
func WithContextProvider(cp ...ContextProvider) Option {
	return func(e *Agent) {
		for _, p := range cp {
			if p != nil {
				e.contextProviders = append(e.contextProviders, p)
			}
		}
	}
}

func WithDefaultRetry(maxAttempts int, baseDelay time.Duration) Option {
	return func(e *Agent) {
		e.retry = RetryPolicyFunc(func(attempt int, err error) RetryDecision {
			if attempt >= maxAttempts || err == nil || !retryableError(err) {
				return RetryDecision{}
			}
			return RetryDecision{Retry: true, Delay: baseDelay * time.Duration(1<<attempt)}
		})
	}
}
