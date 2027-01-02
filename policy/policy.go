// Package policy implements Axle's loop governance subsystem:
// declarative stop guards (MaxSteps, MaxTotalTokens, MaxDuration, RepeatFail,
// StopFunc), live cross-subagent SharedBudget, terminal WrapUp conversion,
// and built-in ephemeral loop notices.
package policy

import (
	"context"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

const (
	DefaultMaxSteps        = 64
	DefaultRepeatFailLimit = 3
)

// BasePolicy is an embeddable no-op runtime.Policy so concrete policies
// only implement the hooks they participate in.
type BasePolicy struct{}

func (BasePolicy) BeforeModel(context.Context, runtime.StepState) runtime.Decision {
	return runtime.Decision{Action: runtime.DecisionContinue}
}

func (BasePolicy) AfterTools(context.Context, runtime.StepState, []runtime.ToolCall, []runtime.ContentBlock) runtime.Decision {
	return runtime.Decision{Action: runtime.DecisionContinue}
}

func (BasePolicy) OnFinish(context.Context, runtime.StepState) (bool, error) {
	return false, nil
}

func (BasePolicy) OnInput(context.Context) {}

// DefaultGuards returns Axle's default execution guards: MaxSteps(64) and RepeatFail(3).
func DefaultGuards() []runtime.Policy {
	return []runtime.Policy{
		MaxSteps(DefaultMaxSteps),
		RepeatFail(DefaultRepeatFailLimit),
	}
}

// WithGuards composes custom stop/budget guards ahead of Notices().
func WithGuards(guards ...runtime.Policy) []runtime.Policy {
	out := make([]runtime.Policy, 0, len(guards)+1)
	for _, g := range guards {
		if g != nil {
			out = append(out, g)
		}
	}
	out = append(out, Notices())
	return out
}

// DefaultPolicies returns Axle's standard built-in loop policy chain:
// MaxSteps(64), RepeatFail(3), and Notices().
func DefaultPolicies() []runtime.Policy {
	return WithGuards(DefaultGuards()...)
}

// Chain composes an ordered slice of policies into a single runtime.Policy.
// Calling ClonePolicy produces an isolated per-run chain so stateful policies
// (such as RepeatFail) never race across concurrent sessions.
func Chain(policies ...runtime.Policy) runtime.Policy {
	var list []runtime.Policy
	for _, p := range policies {
		if p != nil {
			list = append(list, p)
		}
	}
	if len(list) == 0 {
		return nil
	}
	return &policyChain{items: list}
}

// NewRunPolicy clones p (when stateful) and binds cross-policy metadata such as
// step/failure/concurrency budgets so Notices see live limits accurately.
func NewRunPolicy(p runtime.Policy, maxConcurrency int) runtime.Policy {
	if p == nil {
		return nil
	}
	if cl, ok := p.(runtime.PolicyCloner); ok {
		p = cl.ClonePolicy()
	}
	if ch, ok := p.(*policyChain); ok {
		ch.bindMetadata(maxConcurrency)
	}
	return p
}

// MaxTokenLimit inspects a policy chain and returns the tightest configured
// MaxTotalTokens limit (or 0 if unbounded).
func MaxTokenLimit(policies ...runtime.Policy) int {
	limit := 0
	var scan func(runtime.Policy)
	scan = func(p runtime.Policy) {
		switch v := p.(type) {
		case *policyChain:
			for _, item := range v.items {
				scan(item)
			}
		case maxTotalTokensPolicy:
			if v.limit > 0 && (limit == 0 || v.limit < limit) {
				limit = v.limit
			}
		case budgetGuardPolicy:
			if v.budget != nil {
				if lim := v.budget.Limit(); lim > 0 && (limit == 0 || lim < limit) {
					limit = lim
				}
			}
		}
	}
	for _, p := range policies {
		scan(p)
	}
	return limit
}

type policyChain struct {
	items          []runtime.Policy
	maxConcurrency int
	bound          bool
}

func (c *policyChain) ClonePolicy() runtime.Policy {
	cloned := make([]runtime.Policy, len(c.items))
	for i, p := range c.items {
		if cl, ok := p.(runtime.PolicyCloner); ok {
			cloned[i] = cl.ClonePolicy()
		} else {
			cloned[i] = p
		}
	}
	cp := &policyChain{items: cloned, maxConcurrency: c.maxConcurrency}
	if c.bound {
		cp.bindMetadata(c.maxConcurrency)
	}
	return cp
}

type budgetSnapshot struct {
	maxSteps       int
	repeatLimit    int
	maxConcurrency int
	failTracker    *repeatFailPolicy
}

func (c *policyChain) bindMetadata(maxConcurrency int) {
	c.maxConcurrency = maxConcurrency
	c.bound = true
	meta := budgetSnapshot{maxConcurrency: maxConcurrency}
	if meta.maxConcurrency <= 0 {
		meta.maxConcurrency = runtime.DefaultMaxToolConcurrency
	}
	var scan func(runtime.Policy)
	scan = func(p runtime.Policy) {
		switch v := p.(type) {
		case *policyChain:
			for _, item := range v.items {
				scan(item)
			}
		case maxStepsPolicy:
			if v.limit > 0 && (meta.maxSteps == 0 || v.limit < meta.maxSteps) {
				meta.maxSteps = v.limit
			}
		case *repeatFailPolicy:
			if v.limit > 0 && (meta.repeatLimit == 0 || v.limit < meta.repeatLimit) {
				meta.repeatLimit = v.limit
				meta.failTracker = v
			}
		}
	}
	for _, p := range c.items {
		scan(p)
	}
	var attach func(*policyChain)
	attach = func(ch *policyChain) {
		for i, p := range ch.items {
			switch v := p.(type) {
			case *policyChain:
				attach(v)
			case *noticePolicy:
				cp := *v
				cp.meta = meta
				ch.items[i] = &cp
			}
		}
	}
	attach(c)
}

func (c *policyChain) BeforeModel(ctx context.Context, st runtime.StepState) runtime.Decision {
	var (
		merged    = runtime.Decision{Action: runtime.DecisionContinue}
		reminders []string
		hasWrapUp bool
		wrapUp    wrapUpPolicy
		notices   []*noticePolicy
	)
	for _, p := range c.items {
		if wp, ok := p.(wrapUpPolicy); ok {
			hasWrapUp = true
			wrapUp = wp
			continue
		}
		if np, ok := p.(*noticePolicy); ok {
			notices = append(notices, np)
			continue
		}
		// Keep evaluating remaining hard guards when a prior stop is StopMaxSteps
		// so hard limits like MaxDuration or MaxTotalTokens cannot be bypassed by WrapUp.
		if merged.Action == runtime.DecisionStop && merged.StopReason != runtime.StopMaxSteps {
			continue
		}
		dec := p.BeforeModel(ctx, st)
		if merged.Action != runtime.DecisionStop {
			if dec.Model != "" {
				merged.Model = dec.Model
			}
			if dec.Reasoning != "" {
				merged.Reasoning = dec.Reasoning
			}
			if trimmed := strings.TrimSpace(dec.Reminder); trimmed != "" {
				reminders = append(reminders, trimmed)
			}
		}
		if dec.Action != runtime.DecisionContinue {
			if merged.Action != runtime.DecisionStop || dec.StopReason != runtime.StopMaxSteps {
				merged.Action = dec.Action
				merged.StopReason = dec.StopReason
			}
		}
	}
	if hasWrapUp && merged.Action == runtime.DecisionStop {
		dec := wrapUp.maybeConvert(ctx, st, merged)
		merged.Action = dec.Action
		merged.StopReason = dec.StopReason
		if trimmed := strings.TrimSpace(dec.Reminder); trimmed != "" {
			reminders = append(reminders, trimmed)
		}
	}
	if merged.Action != runtime.DecisionStop {
		for _, np := range notices {
			if text := np.build(st, merged.Action == runtime.DecisionFinalTurn); text != "" {
				reminders = append(reminders, text)
			}
		}
	}
	if len(reminders) > 0 {
		merged.Reminder = strings.Join(reminders, "\n\n")
	}
	return merged
}

func (c *policyChain) AfterTools(ctx context.Context, st runtime.StepState, calls []runtime.ToolCall, blocks []runtime.ContentBlock) runtime.Decision {
	var (
		merged    = runtime.Decision{Action: runtime.DecisionContinue}
		reminders []string
	)
	for _, p := range c.items {
		dec := p.AfterTools(ctx, st, calls, blocks)
		if dec.Model != "" {
			merged.Model = dec.Model
		}
		if dec.Reasoning != "" {
			merged.Reasoning = dec.Reasoning
		}
		if trimmed := strings.TrimSpace(dec.Reminder); trimmed != "" {
			reminders = append(reminders, trimmed)
		}
		if dec.Action != runtime.DecisionContinue {
			merged.Action = dec.Action
			merged.StopReason = dec.StopReason
			break
		}
	}
	if len(reminders) > 0 {
		merged.Reminder = strings.Join(reminders, "\n\n")
	}
	return merged
}

func (c *policyChain) OnFinish(ctx context.Context, st runtime.StepState) (bool, error) {
	for _, p := range c.items {
		cont, err := p.OnFinish(ctx, st)
		if err != nil || cont {
			return cont, err
		}
	}
	return false, nil
}

func (c *policyChain) OnInput(ctx context.Context) {
	for _, p := range c.items {
		p.OnInput(ctx)
	}
}
