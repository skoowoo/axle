package runtime

import (
	"fmt"
	"strings"
	"time"

	"github.com/skoowoo/axle/agsh/sandbox"
)

// EnvironmentInfo is a compact, cache-stable snapshot of the shell runtime's
// dialect, sandbox posture, and resource limits.
type EnvironmentInfo struct {
	Shell              string               `json:"shell"`
	Dialect            string               `json:"dialect"`
	Stateful           bool                 `json:"stateful"`
	Sandbox            sandbox.Capabilities `json:"sandbox"`
	Network            string               `json:"network"`
	RestrictReads      bool                 `json:"restrict_reads"`
	AllowTempWrite     bool                 `json:"allow_temp_write"`
	AllowCacheWrite    bool                 `json:"allow_cache_write"`
	SensitiveProtected bool                 `json:"sensitive_protected"`
	ScrubSensitiveEnv  bool                 `json:"scrub_sensitive_env"`
	Builtins           []string             `json:"builtins,omitempty"`
	DefaultTimeout     time.Duration        `json:"default_timeout,omitempty"`
	OutputMaxBytes     int                  `json:"output_max_bytes,omitempty"`
	ArtifactSpill      bool                 `json:"artifact_spill"`
}

// EnvironmentInfo returns a factual snapshot of this Shell's configuration and
// active execution boundaries.
func (s *Shell) EnvironmentInfo() EnvironmentInfo {
	info := EnvironmentInfo{
		Shell:             "agsh",
		Dialect:           "POSIX/Bash subset (mvdan.cc/sh/v3)",
		Stateful:          true,
		Network:           sandbox.NetworkMode(s.networkMode.Load()).String(),
		AllowTempWrite:    !s.denyTempWrite,
		AllowCacheWrite:   !s.denyCacheWrite,
		ScrubSensitiveEnv: s.scrubSensitiveEnv,
		DefaultTimeout:    s.timeout,
		OutputMaxBytes:    s.outCfg.MaxBytes,
		ArtifactSpill:     strings.TrimSpace(s.outCfg.ArtifactDir) != "",
	}
	if s.sandbox != nil {
		info.Sandbox = s.sandbox.Capabilities()
	} else {
		info.Sandbox = sandbox.Noop{}.Capabilities()
	}
	if pg := s.currentPathGuard(); pg != nil {
		info.RestrictReads = pg.RestrictReads()
		info.SensitiveProtected = len(pg.DeniedReadPaths()) > 0
	}
	if s.builtins != nil {
		info.Builtins = s.builtins.Names()
	}
	return info
}

// FormatToolDescription renders EnvironmentInfo as a compact, factual description
// suitable for direct use as a bash tool's specification description.
func (info EnvironmentInfo) FormatToolDescription() string {
	var lines []string

	stateDesc := "stateful: cwd, variables, functions, and '&' background jobs persist across calls and stop on session close"
	if !info.Stateful {
		stateDesc = "ephemeral: shell state resets after each call"
	}
	lines = append(lines, fmt.Sprintf("Execute shell commands in the workspace via %s (%s, %s).", info.Shell, info.Dialect, stateDesc))

	lines = append(lines, "Differences vs GNU bash: non-interactive (stdin=/dev/null, no ~/.bashrc, no fg/bg/coproc/enable -f); $! is a virtual job ID (e.g. g1, not an OS PID; manage via jobs/wait/kill %1).")

	var limits []string
	if info.Sandbox.Enforcing {
		var sb []string
		sb = append(sb, "network="+info.Network)
		if info.RestrictReads {
			sb = append(sb, "reads restricted")
		}
		if info.AllowTempWrite && info.AllowCacheWrite {
			sb = append(sb, "writes=workspace+tmp/cache")
		} else if info.AllowTempWrite {
			sb = append(sb, "writes=workspace+tmp")
		} else if info.AllowCacheWrite {
			sb = append(sb, "writes=workspace+cache")
		} else {
			sb = append(sb, "writes=workspace-only")
		}
		if info.SensitiveProtected || info.ScrubSensitiveEnv {
			sb = append(sb, "secrets blocked")
		}
		limits = append(limits, fmt.Sprintf("sandbox=%s enforcing (%s)", info.Sandbox.Name, strings.Join(sb, ", ")))
	}
	if info.OutputMaxBytes > 0 {
		outDesc := formatByteLimit(info.OutputMaxBytes) + "/stream"
		if info.ArtifactSpill {
			outDesc += " (overflow spills to readable file)"
		}
		limits = append(limits, "output "+outDesc)
	}
	if info.DefaultTimeout > 0 {
		limits = append(limits, "timeout "+formatDurationCompact(info.DefaultTimeout))
	}
	if len(info.Builtins) > 0 {
		limits = append(limits, "builtins="+strings.Join(info.Builtins, ","))
	}
	if len(limits) > 0 {
		lines = append(lines, "Runtime: "+strings.Join(limits, "; ")+".")
	}

	return strings.Join(lines, "\n")
}

func formatByteLimit(n int) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n/(1<<20))
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n/(1<<10))
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

func formatDurationCompact(d time.Duration) string {
	if d%time.Minute == 0 && d >= time.Minute {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	if d%time.Second == 0 && d >= time.Second {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}
