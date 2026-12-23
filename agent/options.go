package agent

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

func WithBaseInstructions(s string) Option {
	return func(e *Agent) { e.baseInstructions = s }
}

func WithHostInstructions(s string, replaceBase bool) Option {
	return func(e *Agent) {
		e.hostInstructions = s
		e.replaceBase = replaceBase
	}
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

func WithStopCondition(sc StopCondition) Option {
	return func(e *Agent) { e.stopCondition = sc }
}

func WithMaxSteps(n int) Option {
	return func(e *Agent) {
		e.stopCondition = StopConditionFunc(func(_ context.Context, s StopState) (bool, string) {
			if n > 0 && s.Step >= n {
				return true, "max_steps"
			}
			return false, ""
		})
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
