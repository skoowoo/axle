package runtime

import (
	"fmt"
	"strings"
	"time"

	"github.com/skoowoo/axle/agsh/policy"
	"github.com/skoowoo/axle/agsh/sandbox"
)

// EnvironmentInfo is a compact, cache-stable snapshot of the shell runtime's
// dialect, sandbox posture, and resource limits (for SDK diagnostics and tool descriptions).
type EnvironmentInfo struct {
	Shell              string               `json:"shell"`
	Dialect            string               `json:"dialect"`
	Stateful           bool                 `json:"stateful"`
	ReadOnly           bool                 `json:"read_only"`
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
		Stateful:          false,
		ReadOnly:          s.policyMode() == policy.ModeReadOnly,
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

// FormatToolDescription renders a minimal, standard shell tool description,
// surfacing only hard planning constraints (read-only mode or disabled network)
// without leaking internal runtime implementation details.
func (info EnvironmentInfo) FormatToolDescription() string {
	var notes []string
	if info.ReadOnly {
		notes = append(notes, "read-only")
	}
	if info.Sandbox.Enforcing && info.Network == sandbox.NetworkNone.String() {
		notes = append(notes, "network disabled")
	}
	if len(notes) == 0 {
		return "Execute a shell command in the workspace."
	}
	return fmt.Sprintf("Execute a shell command in the workspace (%s).", strings.Join(notes, "; "))
}
