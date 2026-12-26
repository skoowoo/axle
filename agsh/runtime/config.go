package runtime

import (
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
// Zero values follow a permissive "mechanism, not forced policy" posture:
// no forced timeout, no output truncation, no env overrides, full sandbox
// network access, and no hardcoded sensitive-path denials unless opted in.
type Config struct {
	// SessionID identifies this shell session in audit events.
	SessionID string
	// Dir is the initial working directory. Defaults to os.Getwd().
	Dir string
	// Stdin optionally provides standard input. If nil, an empty EOF reader
	// (equivalent to /dev/null) is used so commands never block waiting for a TTY.
	Stdin io.Reader

	// Policy evaluates commands and shell-level file accesses (and carries PathGuard
	// for workspace root and path allow/ask/deny rules).
	// If nil, defaults to policy.ModeAsk with a PathGuard anchored at Dir.
	Policy policy.Engine
	// Approver handles policy.Ask verdicts at runtime. Defaults to DenyApprover.
	Approver Approver
	// BatchApproval enables pre-flight batch approval in ModeAsk for static scripts
	// containing multiple Ask operations, preventing partial side effects on rejection.
	BatchApproval bool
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
