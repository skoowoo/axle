package runtime

import (
	"context"
	"strings"
	"sync"
)

// --- Public Context Hooks ---

// WithToolExecutionHooks binds parent tool hooks to ctx so delegated tools
// (such as sub-agents) receive event forwarding and live usage rollup.
func WithToolExecutionHooks(ctx context.Context, hooks ToolExecutionHooks) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cp := hooks
	return context.WithValue(ctx, parentToolCtxKey{}, &cp)
}

// ToolCallIDFromContext returns the active tool call ID inside a running Tool.Execute
// (or any nested Approver/callback invoked with that context), or "" if unavailable.
func ToolCallIDFromContext(ctx context.Context) string {
	if h := parentToolHooksFromContext(ctx); h != nil {
		return h.ToolCallID
	}
	return ""
}

// WithSubAgentContext marks ctx as executing inside a sub-agent invocation and
// binds it to the enclosing parent Agent run (when present) for automatic:
//   - event forwarding as EventSubAgent onto the parent's EventSink,
//   - token usage rollup into the parent's TotalUsage and MaxTotalTokens budget,
//   - structural enforcement blocking nested sub-agents, interactive tools, approvals, and suspends.
func WithSubAgentContext(ctx context.Context, name, toolCallID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	toolCallID = strings.TrimSpace(toolCallID)

	scope := &subAgentScope{
		name:       name,
		toolCallID: toolCallID,
	}
	if parent := parentToolHooksFromContext(ctx); parent != nil {
		if scope.name == "" {
			scope.name = parent.ToolName
		}
		if scope.toolCallID == "" {
			scope.toolCallID = parent.ToolCallID
		}
		if parent.Emit != nil {
			parentSessionID := parent.SessionID
			parentStep := parent.Step
			subName := scope.name
			callID := scope.toolCallID
			emitFn := parent.Emit
			scope.forwardEvent = func(ev Event) {
				emitFn(Event{
					Type:      EventSubAgent,
					SessionID: parentSessionID,
					Step:      parentStep,
					SubAgent: &SubAgentEvent{
						Name:       subName,
						ToolCallID: callID,
						Event:      ev,
					},
				})
			}
		}
		if parent.AddSubUsage != nil {
			scope.reportUsage = parent.AddSubUsage
		}
		if parent.BudgetExceeded != nil {
			scope.budgetExceeded = parent.BudgetExceeded
		}
	}
	if scope.name == "" {
		scope.name = "subagent"
	}
	return context.WithValue(ctx, subAgentScopeCtxKey{}, scope)
}

// InSubAgent reports whether ctx is executing inside a sub-agent scope.
func InSubAgent(ctx context.Context) bool {
	return subAgentScopeFromContext(ctx) != nil
}

// --- Internal Scope & Usage Rollup ---

type parentToolCtxKey struct{}
type subAgentScopeCtxKey struct{}

func parentToolHooksFromContext(ctx context.Context) *ToolExecutionHooks {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(parentToolCtxKey{}).(*ToolExecutionHooks)
	return h
}

type subAgentScope struct {
	name           string
	toolCallID     string
	forwardEvent   func(Event)
	reportUsage    func(Usage)
	budgetExceeded func() bool
}

func subAgentScopeFromContext(ctx context.Context) *subAgentScope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(subAgentScopeCtxKey{}).(*subAgentScope)
	return s
}

func (s *subAgentScope) addUsage(u Usage) {
	if s != nil && s.reportUsage != nil && u.Total() > 0 {
		s.reportUsage(u)
	}
}

func (s *subAgentScope) isBudgetExceeded() bool {
	return s != nil && s.budgetExceeded != nil && s.budgetExceeded()
}

// usageAccumulator tracks live cumulative usage (parent base + concurrent sub-agents)
// so sub-agent tokens roll up accurately into the parent's RunResult.TotalUsage and
// respect the parent's MaxTotalTokens budget even mid-flight.
type usageAccumulator struct {
	mu          sync.Mutex
	parentUsage Usage
	subDelta    Usage
	limit       int
}

func newUsageAccumulator(limit int) *usageAccumulator {
	return &usageAccumulator{limit: limit}
}

func (a *usageAccumulator) setParentUsage(u Usage) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.parentUsage = u
	a.mu.Unlock()
}

func (a *usageAccumulator) addSubUsage(u Usage) {
	if a == nil || u.Total() == 0 {
		return
	}
	a.mu.Lock()
	a.subDelta.Add(u)
	a.mu.Unlock()
}

func (a *usageAccumulator) drainSubUsage() Usage {
	if a == nil {
		return Usage{}
	}
	a.mu.Lock()
	d := a.subDelta
	a.subDelta = Usage{}
	a.mu.Unlock()
	return d
}

func (a *usageAccumulator) exceeded() bool {
	if a == nil || a.limit <= 0 {
		return false
	}
	a.mu.Lock()
	total := a.parentUsage.Total() + a.subDelta.Total()
	a.mu.Unlock()
	return total >= a.limit
}
