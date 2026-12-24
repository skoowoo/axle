package runtime

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/agsh/audit"
	"github.com/skoowoo/agsh/builtin"
	"github.com/skoowoo/agsh/output"
	"github.com/skoowoo/agsh/policy"
	"github.com/skoowoo/agsh/sandbox"
)

const (
	// DefaultTimeout is the per-Run execution timeout when no deadline is set.
	DefaultTimeout = 2 * time.Minute
	// DefaultKillGrace is the grace period between SIGTERM and SIGKILL on cancel.
	DefaultKillGrace = 2 * time.Second
)

// Config configures a Shell instance. Zero values pick safe, agent-friendly defaults.
type Config struct {
	// SessionID identifies this shell session in audit events.
	SessionID string
	// Dir is the initial working directory. Defaults to os.Getwd().
	Dir string
	// Env overrides the base environment (KEY=VALUE entries).
	// If nil, inherits os.Environ().
	Env []string
	// NonInteractive injects agent-safe environment guards (CI=1, NO_COLOR=1,
	// GIT_PAGER=cat, GIT_TERMINAL_PROMPT=0, PAGER=cat, TERM=dumb) and binds
	// stdin to /dev/null unless Stdin is explicitly provided.
	// Defaults to true when NonInteractiveSet is false; use DisableNonInteractive to turn off.
	DisableNonInteractive bool
	// Stdin optionally provides standard input. If nil in non-interactive mode,
	// an empty EOF reader is used so commands never block waiting for a TTY.
	Stdin io.Reader

	// Policy evaluates commands and shell-level file accesses.
	// If nil, defaults to policy.ModeSafe with a PathGuard anchored at Dir.
	Policy policy.Engine
	// PathGuard enforces workspace root boundaries (including cd/pushd).
	// If nil and Policy is *policy.DefaultEngine, inherits Policy.PathGuard().
	PathGuard *policy.PathGuard
	// Approver handles policy.Ask verdicts at runtime. Defaults to DenyApprover.
	Approver Approver

	// Sandbox optionally wraps external commands in an OS-level sandbox (Seatbelt / Landlock).
	// Defaults to sandbox.Noop when nil.
	Sandbox sandbox.Sandbox
	// NetworkMode controls child-process network access inside OS sandboxes.
	// If nil, defaults to NetworkAll in ModeBypass and NetworkNone otherwise.
	NetworkMode *sandbox.NetworkMode
	// WritablePaths grants additional writable paths to OS sandboxes (e.g. build cache).
	WritablePaths []string
	// DisableProtectGitHooks disables default write-blocking of .git/hooks and .git/config
	// inside OS sandboxes.
	DisableProtectGitHooks bool
	// ScrubEnv strips sensitive credential and agent-socket env vars before spawning
	// external commands.
	ScrubEnv bool
	// PassEnv preserves specific env keys even when ScrubEnv is true.
	PassEnv []string
	// Builtins optionally registers pure-Go in-process commands.
	Builtins *builtin.Registry
	// Audit receives structured runtime events. Defaults to audit.NopSink.
	Audit audit.Sink

	// Output controls output sanitization, head/tail budgets, and artifact spilling.
	Output output.BudgetConfig
	// Timeout is the default per-Run timeout if ctx has no earlier deadline.
	// Set to < 0 to disable default timeout.
	Timeout time.Duration
	// KillGrace is the wait window after SIGTERM before SIGKILLing a process group.
	KillGrace time.Duration
	// StreamStdout / StreamStderr optionally mirror live output while still
	// capturing and budgeting it.
	StreamStdout io.Writer
	StreamStderr io.Writer
}

// buildEnviron constructs the initial environment slice with agent-safe defaults
// that prevent interactive pagers, color codes, and credential prompts from hanging.
func buildEnviron(base []string, nonInteractive bool) []string {
	if base == nil {
		base = os.Environ()
	}
	if !nonInteractive {
		out := make([]string, len(base))
		copy(out, base)
		return out
	}

	overrides := map[string]string{
		"CI":                  "1",
		"NO_COLOR":            "1",
		"CLICOLOR":            "0",
		"TERM":                "dumb",
		"PAGER":               "cat",
		"GIT_PAGER":           "cat",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ASKPASS":         "true",
		"SSH_ASKPASS":         "true",
		"DEBIAN_FRONTEND":     "noninteractive",
		"HOMEBREW_NO_AUTO_UPDATE": "1",
		"AGSH":                "1",
	}

	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]struct{}, len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if v, exists := overrides[k]; exists {
			out = append(out, k+"="+v)
			seen[k] = struct{}{}
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if _, ok := seen[k]; !ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func resolveAbs(baseDir, p string) string {
	if p == "" {
		return filepath.Clean(baseDir)
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}
