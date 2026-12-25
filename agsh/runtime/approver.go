package runtime

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/agsh/policy"
)

// ApprovalRequest describes an operation that received policy.Ask and needs
// a runtime allow/deny decision (e.g. from an interactive terminal prompt or
// M3 JSON-RPC approval callback).
type ApprovalRequest struct {
	Kind     string        // "command", "file", or "batch"
	Argv     []string      // set when Kind == "command"
	Path     string        // set when Kind == "file"
	Op       policy.FileOp // set when Kind == "file"
	Script   string        // full command string when Kind == "batch"
	SubItems []string      // individual sub-operations requiring approval when Kind == "batch"
	Scopes   []string      // distinct safe approval scopes when all operations in Kind=="batch" are safely scoped
	Cwd      string
	Decision policy.Decision
}

// RejectionError may be returned by an Approver when the user explicitly rejects
// an approval request with optional guidance/feedback (e.g. "keep it as one commit").
type RejectionError struct {
	Reason string
}

func (e *RejectionError) Error() string {
	r := strings.TrimSpace(e.Reason)
	if r == "" {
		return "user denied approval"
	}
	return "user denied approval: " + r
}

// AsRejectionError extracts a *RejectionError from err when present.
func AsRejectionError(err error) (*RejectionError, bool) {
	var re *RejectionError
	if errors.As(err, &re) {
		return re, true
	}
	return nil, false
}

// Approver decides whether an Ask-verdict operation may proceed.
// Returning (true, nil) permits the operation; returning (false, nil) denies it.
// Returning a non-nil error denies it and surfaces the error.
type Approver interface {
	Approve(ctx context.Context, req ApprovalRequest) (bool, error)
}

// DenyApprover rejects every Ask request (safe default for non-interactive agents).
type DenyApprover struct{}

func (DenyApprover) Approve(_ context.Context, _ ApprovalRequest) (bool, error) {
	return false, nil
}

// AllowApprover approves every Ask request (useful for testing or trusted callers).
type AllowApprover struct{}

func (AllowApprover) Approve(_ context.Context, _ ApprovalRequest) (bool, error) {
	return true, nil
}

// ApproverFunc adapts a function to Approver.
type ApproverFunc func(ctx context.Context, req ApprovalRequest) (bool, error)

func (f ApproverFunc) Approve(ctx context.Context, req ApprovalRequest) (bool, error) {
	if f == nil {
		return false, nil
	}
	return f(ctx, req)
}
