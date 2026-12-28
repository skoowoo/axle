package runtime

import (
	"context"
	"errors"
	"strings"
)

type PermissionAction string

const (
	// PermissionPass indicates a layered PermissionPolicy has no opinion and
	// delegates evaluation to the next policy in a composed chain.
	PermissionPass  PermissionAction = ""
	PermissionAllow PermissionAction = "allow"
	PermissionDeny  PermissionAction = "deny"
	PermissionAsk   PermissionAction = "ask"
)

type PermissionDecision struct {
	Action PermissionAction
	Reason string
}

type PermissionPolicy interface {
	Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)
}

type PermissionPolicyFunc func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error)

func (f PermissionPolicyFunc) Evaluate(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
	return f(ctx, call, spec)
}

// ComposePermissionPolicies layers policies in order. Each policy returning
// PermissionPass (empty Action) falls through to the next; the first concrete
// Allow, Ask, or Deny decision wins. If every policy passes, PermissionAsk is
// returned (failing closed when no Approver is configured).
func ComposePermissionPolicies(policies ...PermissionPolicy) PermissionPolicy {
	var chain []PermissionPolicy
	for _, p := range policies {
		if p != nil {
			chain = append(chain, p)
		}
	}
	return PermissionPolicyFunc(func(ctx context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
		for _, p := range chain {
			dec, err := p.Evaluate(ctx, call, spec)
			if err != nil {
				return PermissionDecision{}, err
			}
			if dec.Action != PermissionPass {
				return dec, nil
			}
		}
		return PermissionDecision{Action: PermissionAsk, Reason: "no permission policy matched"}, nil
	})
}

type Approver interface {
	Approve(ctx context.Context, call ToolCall, reason string) (bool, error)
}

type ApproverFunc func(ctx context.Context, call ToolCall, reason string) (bool, error)

func (f ApproverFunc) Approve(ctx context.Context, call ToolCall, reason string) (bool, error) {
	return f(ctx, call, reason)
}

// UserRejectionError may be returned by an Approver when the user explicitly denies
// a tool call with guidance/feedback. Unlike arbitrary approver errors, it is surfaced
// back to the model as a non-fatal tool error so the agent can adjust its plan.
type UserRejectionError struct {
	Reason string
}

func (e *UserRejectionError) Error() string {
	r := strings.TrimSpace(e.Reason)
	if r == "" {
		return "tool call rejected by user"
	}
	return "tool call rejected by user: " + r
}

// AsUserRejectionError extracts a *UserRejectionError from err when present.
func AsUserRejectionError(err error) (*UserRejectionError, bool) {
	var rej *UserRejectionError
	if errors.As(err, &rej) {
		return rej, true
	}
	return nil, false
}
