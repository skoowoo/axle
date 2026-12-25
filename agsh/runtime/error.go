// Package runtime implements the agsh shell execution engine on top of
// mvdan.cc/sh/v3/interp with post-expansion policy enforcement, workspace
// boundary guards, non-interactive safety defaults, process-group cleanup,
// bounded output capture, and structured auditing.
package runtime

import (
	"fmt"
	"strings"

	"github.com/skoowoo/axle/agsh/policy"
)

// PolicyError is returned (wrapped in interp.Fatal) when runtime policy
// blocks a command, builtin, or filesystem operation.
type PolicyError struct {
	Kind     string          // "command", "file", "dir", "builtin"
	Target   string          // formatted command argv or path
	Decision policy.Decision // structured policy verdict
}

func (e *PolicyError) Error() string {
	if e == nil {
		return ""
	}
	if e.Decision.Reason != "" {
		return fmt.Sprintf("agsh policy %s (%s %q): %s", e.Decision.Action, e.Kind, e.Target, e.Decision.Reason)
	}
	return fmt.Sprintf("agsh policy %s (%s %q)", e.Decision.Action, e.Kind, e.Target)
}

func formatArgv(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return strings.Join(argv, " ")
}
