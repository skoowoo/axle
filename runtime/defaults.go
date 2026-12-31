package runtime

import (
	"context"
	"errors"
	"net"
	"time"
)

const (
	DefaultToolTimeout        = 5 * time.Minute
	DefaultMaxToolConcurrency = 8
)

// DefaultRetryPolicy retries transient model errors up to 3 times with exponential backoff.
func DefaultRetryPolicy(attempt int, err error) RetryDecision {
	if attempt >= 3 || err == nil || !retryableError(err) {
		return RetryDecision{}
	}
	return RetryDecision{Retry: true, Delay: 400 * time.Millisecond * time.Duration(1<<attempt)}
}

// DefaultPermissionChecker allows statically ReadOnly tools and asks approval for all others.
func DefaultPermissionChecker(_ context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
	if spec.ReadOnly {
		return PermissionDecision{Action: PermissionAllow}, nil
	}
	return PermissionDecision{Action: PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
}

// DenyApprover returns a fail-closed Approver that rejects every Ask decision without
// prompting or suspending. Pass it in RunInput.Approver to run unattended turns on a
// shared interactive Agent/Harness.
func DenyApprover() Approver { return denyApprover{} }

type denyApprover struct{}

func (denyApprover) Approve(_ context.Context, _ ToolCall, _ string) (bool, error) {
	return false, nil
}

type noopPromptComposer struct{}

func (noopPromptComposer) Compose(context.Context, PromptState) (SystemPrompt, error) {
	return SystemPrompt{}, nil
}

type passthroughSessionEngine struct{}

func (passthroughSessionEngine) Project(_ context.Context, records []Record) ([]Message, error) {
	return ProjectRecords(records), nil
}

func (passthroughSessionEngine) MaybeCompact(_ context.Context, req SessionCompactRequest) ([]Record, *Usage, error) {
	return req.Records, nil, nil
}

func (passthroughSessionEngine) ForceCompact(_ context.Context, req SessionCompactRequest, _ string) ([]Record, *Usage, error) {
	return req.Records, nil, nil
}

func retryableError(err error) bool {
	if _, retryable := ClassifyError(err); retryable {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && (ne.Timeout() || ne.Temporary())
}
