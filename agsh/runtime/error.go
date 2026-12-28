// Package runtime implements the agsh shell execution engine on top of
// mvdan.cc/sh/v3/interp with binary execution hooks, workspace path guards,
// OS-level sandboxing, non-interactive safety defaults, process-group cleanup,
// bounded output capture, and structured auditing.
package runtime

import (
	"fmt"
	"strings"
)

// BlockError is returned (wrapped in interp.Fatal) when PathGuard, read-only
// posture, or a host hook (BeforeRun / BeforeExec / BeforeFile / BeforeDir)
// blocks an operation. Unwrap preserves the host's underlying error verbatim.
type BlockError struct {
	Kind   string // "run", "command", "file", "dir", "builtin"
	Target string // formatted command argv, path, or script
	Reason string
	Cause  error
}

func (e *BlockError) Error() string {
	if e == nil {
		return ""
	}
	if e.Reason != "" {
		return fmt.Sprintf("agsh blocked (%s %q): %s", e.Kind, e.Target, e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("agsh blocked (%s %q): %s", e.Kind, e.Target, e.Cause.Error())
	}
	return fmt.Sprintf("agsh blocked (%s %q)", e.Kind, e.Target)
}

func (e *BlockError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func wrapBlockError(kind, target string, err error) *BlockError {
	if err == nil {
		return nil
	}
	if be, ok := err.(*BlockError); ok {
		return be
	}
	return &BlockError{
		Kind:   kind,
		Target: target,
		Reason: err.Error(),
		Cause:  err,
	}
}

func formatArgv(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return strings.Join(argv, " ")
}
