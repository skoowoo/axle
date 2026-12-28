package runtime

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle/agsh/audit"
	"github.com/skoowoo/axle/agsh/builtin"
	"github.com/skoowoo/axle/agsh/output"
	"github.com/skoowoo/axle/agsh/policy"
	"github.com/skoowoo/axle/agsh/sandbox"
)

const defaultKillGrace = 2 * time.Second

// ExecEvent describes a post-expansion command about to execute.
type ExecEvent struct {
	Argv           []string
	Cwd            string
	Category       policy.CommandCategory
	CategoryReason string
}

// FileEvent describes a shell-level filesystem access (redirection, source, stat, readdir).
type FileEvent struct {
	Path          string
	Op            policy.FileOp
	Cwd           string
	ExplicitAllow bool // true when PathGuard matched an explicit allow rule
}

// DirEvent describes a cd/pushd directory change.
type DirEvent struct {
	Target string
	Cwd    string
}

// EnvConfig controls shell environment inheritance, explicit variable overrides,
// anti-hang defaults, and child-process variable allow/deny filtering.
// The zero value inherits os.Environ() with no filtering or overrides.
type EnvConfig struct {
	// Base overrides the inherited base environment (KEY=VALUE entries).
	// If nil, inherits os.Environ().
	Base []string
	// Set injects explicit KEY=VALUE pairs into the shell environment (overriding Base).
	Set map[string]string
	// NonInteractive optionally fills in anti-hang defaults (PAGER=cat, GIT_PAGER=cat,
	// GIT_TERMINAL_PROMPT=0, NO_COLOR=1, TERM=dumb, etc.) for keys not already present
	// in Base or Set. Never injects CI=1 or overwrites existing values.
	NonInteractive bool
	// DenySensitive strips built-in sensitive credential/token env vars before spawning
	// external child processes.
	DenySensitive bool
	// Allow preserves matching env var names (exact or */? glob) even when matched by
	// DenySensitive or Deny.
	Allow []string
	// Deny strips matching env var names (exact or */? glob) before spawning external
	// child processes.
	Deny []string
}

// SandboxConfig groups optional OS-level process isolation settings.
// The zero value disables OS sandboxing.
type SandboxConfig struct {
	// Backend selects the OS sandbox (e.g. sandbox.Resolve("auto")). Nil disables OS sandboxing.
	Backend sandbox.Sandbox
	// Network controls child-process network access inside OS sandboxes.
	// Zero value (sandbox.NetworkAll) permits unrestricted network access.
	Network sandbox.NetworkMode
	// DenyTempWrite disables the default OS-sandbox write allowance for os.TempDir() / /tmp.
	DenyTempWrite bool
	// DenyCacheWrite disables the default OS-sandbox write allowance for OS user cache dirs
	// (os.UserCacheDir() and ~/.cache / $XDG_CACHE_HOME).
	DenyCacheWrite bool
}

// Config configures a Shell instance.
// Zero values follow a pure "mechanism, not business policy" posture:
// workspace boundary via PathGuard (anchored at Dir), no forced timeout,
// no output truncation, no env overrides, and binary host hooks (nil = allow,
// non-nil error = block).
type Config struct {
	// SessionID identifies this shell session in audit events.
	SessionID string
	// Dir is the initial working directory. Defaults to os.Getwd().
	Dir string
	// Stdin optionally provides standard input. If nil, an empty EOF reader
	// (equivalent to /dev/null) is used so commands never block waiting for a TTY.
	Stdin io.Reader

	// PathGuard enforces hard workspace containment and sensitive-path boundaries
	// (also synchronized with OS sandboxes). If nil, defaults to a PathGuard
	// anchored at Dir.
	PathGuard *policy.PathGuard
	// Classifier categorizes commands for ExecEvent, audit logs, and IsReadOnlyScript.
	// Defaults to policy.DefaultClassifier().
	Classifier *policy.Classifier
	// ReadOnly starts the shell with writes disabled (both shell redirections and
	// OS sandbox AllowWrite=false). Toggleable live via Shell.SetAllowWrite.
	ReadOnly bool

	// Binary host hooks: return nil to allow, or any error to block execution
	// (preserving the error verbatim on Result.Err).
	BeforeRun  func(ctx context.Context, script, cwd string) (context.Context, error)
	BeforeExec func(ctx context.Context, ev ExecEvent) error
	BeforeFile func(ctx context.Context, ev FileEvent) error
	BeforeDir  func(ctx context.Context, ev DirEvent) error

	// Env controls environment inheritance, overrides, and child-process filtering.
	Env EnvConfig
	// Sandbox configures optional OS-level sandboxing.
	Sandbox SandboxConfig
	// Builtins optionally registers pure-Go in-process commands.
	Builtins *builtin.Registry
	// Audit receives structured runtime events. Defaults to audit.NopSink.
	Audit audit.Sink
	// Output optionally configures byte/line truncation, ANSI sanitization, and
	// artifact spilling. The zero value captures all output verbatim.
	Output output.BudgetConfig

	// Timeout optionally adds a per-Run timeout if ctx has no earlier deadline.
	// Zero or negative means no extra timeout (controlled solely by ctx).
	Timeout time.Duration
	// StreamStdout / StreamStderr optionally mirror live output while still
	// capturing it.
	StreamStdout io.Writer
	StreamStderr io.Writer
}

// buildEnviron constructs the initial environment slice from EnvConfig.
// Ingress pipeline: scrub inherited Base (or os.Environ()) through baseFilter first
// so host secrets never enter the shell interpreter, then overlay explicitly injected
// Env.Set variables, NonInteractive defaults, and AGSH=1.
func buildEnviron(cfg EnvConfig, baseFilter *sandbox.EnvFilter) []string {
	base := cfg.Base
	if base == nil {
		base = os.Environ()
	}
	if baseFilter != nil {
		base, _ = baseFilter.Filter(base)
	}

	var defaults map[string]string
	if cfg.NonInteractive {
		defaults = map[string]string{
			"AGSH":                "1",
			"NO_COLOR":            "1",
			"CLICOLOR":            "0",
			"TERM":                "dumb",
			"PAGER":               "cat",
			"GIT_PAGER":           "cat",
			"GIT_TERMINAL_PROMPT": "0",
			"GIT_ASKPASS":         "true",
			"SSH_ASKPASS":         "true",
			"DEBIAN_FRONTEND":     "noninteractive",
		}
	} else {
		defaults = map[string]string{
			"AGSH": "1",
		}
	}

	out := make([]string, 0, len(base)+len(cfg.Set)+len(defaults))
	seen := make(map[string]struct{}, len(cfg.Set)+len(defaults))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if v, overridden := cfg.Set[k]; overridden {
			out = append(out, k+"="+v)
			seen[k] = struct{}{}
			continue
		}
		if _, isDefault := defaults[k]; isDefault {
			seen[k] = struct{}{}
		}
		out = append(out, kv)
	}
	for k, v := range cfg.Set {
		if _, ok := seen[k]; !ok {
			out = append(out, k+"="+v)
			seen[k] = struct{}{}
		}
	}
	for k, v := range defaults {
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
