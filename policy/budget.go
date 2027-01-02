package policy

import (
	"context"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// SharedBudget tracks live cumulative token usage across a parent run and any
// concurrent child sub-agent runs, enforcing a shared token ceiling without
// coupling the runtime microkernel to sub-agents.
type SharedBudget struct {
	mu    sync.Mutex
	limit int
	used  runtime.Usage
}

// NewSharedBudget constructs a SharedBudget with an optional token ceiling (0 = unlimited).
func NewSharedBudget(limit int) *SharedBudget {
	if limit < 0 {
		limit = 0
	}
	return &SharedBudget{limit: limit}
}

func (b *SharedBudget) Limit() int {
	if b == nil {
		return 0
	}
	return b.limit
}

func (b *SharedBudget) Add(u runtime.Usage) {
	if b == nil || u.Total() == 0 {
		return
	}
	b.mu.Lock()
	b.used.Add(u)
	b.mu.Unlock()
}

func (b *SharedBudget) Used() runtime.Usage {
	if b == nil {
		return runtime.Usage{}
	}
	b.mu.Lock()
	u := b.used
	b.mu.Unlock()
	return u
}

func (b *SharedBudget) Exceeded() bool {
	if b == nil || b.limit <= 0 {
		return false
	}
	b.mu.Lock()
	over := b.used.Total() >= b.limit
	b.mu.Unlock()
	return over
}

type sharedBudgetKey struct{}

// WithSharedBudget attaches budget onto ctx so child tools (such as sub-agents)
// can roll up usage and enforce the enclosing parent's live token ceiling.
func WithSharedBudget(ctx context.Context, budget *SharedBudget) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sharedBudgetKey{}, budget)
}

// SharedBudgetFromContext extracts the enclosing SharedBudget from ctx, if any.
func SharedBudgetFromContext(ctx context.Context) *SharedBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(sharedBudgetKey{}).(*SharedBudget)
	return b
}

// BudgetMiddleware returns a runtime.ModelMiddleware that records every model
// call's token usage into budget (and any enclosing parent SharedBudget on ctx).
func BudgetMiddleware(budget *SharedBudget) runtime.ModelMiddleware {
	return func(next runtime.Model) runtime.Model {
		return runtime.ModelFunc(func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
			resp, err := next.Generate(ctx, req)
			if resp.Usage.Total() > 0 {
				if budget != nil {
					budget.Add(resp.Usage)
				}
				if parent := SharedBudgetFromContext(ctx); parent != nil && parent != budget {
					parent.Add(resp.Usage)
				}
			}
			return resp, err
		})
	}
}

// BudgetGuard returns a Policy that stops a run once budget (or an enclosing
// parent SharedBudget on ctx) exceeds its token limit.
func BudgetGuard(budget *SharedBudget) runtime.Policy {
	return budgetGuardPolicy{budget: budget}
}

type budgetGuardPolicy struct {
	BasePolicy
	budget *SharedBudget
}

func (p budgetGuardPolicy) BeforeModel(ctx context.Context, _ runtime.StepState) runtime.Decision {
	if p.budget != nil && p.budget.Exceeded() {
		return runtime.Decision{Action: runtime.DecisionStop, StopReason: runtime.StopTokenBudget}
	}
	if parent := SharedBudgetFromContext(ctx); parent != nil && parent.Exceeded() {
		return runtime.Decision{Action: runtime.DecisionStop, StopReason: runtime.StopTokenBudget}
	}
	return runtime.Decision{Action: runtime.DecisionContinue}
}
