package runtime

import (
	"fmt"
	"strings"
	"time"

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
	SandboxWarning     string               `json:"sandbox_warning,omitempty"`
	Network            string               `json:"network"`
	DefaultRead        string               `json:"default_read"`
	IsolateWrites      bool                 `json:"isolate_writes"`
	SensitiveProtected bool                 `json:"sensitive_protected"`
	ScrubSensitiveEnv  bool                 `json:"scrub_sensitive_env"`
	Builtins           []string             `json:"builtins,omitempty"`
	DefaultTimeout     time.Duration        `json:"default_timeout,omitempty"`
	OutputMaxBytes     int                  `json:"output_max_bytes,omitempty"`
	ArtifactSpill      bool                 `json:"artifact_spill"`
}

// SandboxDegradationWarning returns a concise warning when the active OS sandbox
// degraded from auto-detection or cannot enforce the requested network posture.
func SandboxDegradationWarning(caps sandbox.Capabilities, net sandbox.NetworkMode) string {
	if !caps.Enforcing {
		if caps.Detail != "" && caps.Detail != "OS sandboxing disabled" {
			return fmt.Sprintf("OS sandbox unavailable (%s); falling back to user-space guards only", caps.Detail)
		}
		if net == sandbox.NetworkNone {
			return "network=none is not enforced when OS sandboxing is disabled"
		}
		return ""
	}
	if net == sandbox.NetworkNone && !caps.NetworkLimit {
		return fmt.Sprintf("OS sandbox cannot enforce network=none on this host (%s)", caps.Detail)
	}
	return ""
}

// EnvironmentInfo returns a factual snapshot of this Shell's configuration and
// active execution boundaries.
func (s *Shell) EnvironmentInfo() EnvironmentInfo {
	netMode := sandbox.NetworkMode(s.networkMode.Load())
	info := EnvironmentInfo{
		Shell:             "agsh",
		Dialect:           "POSIX/Bash subset (mvdan.cc/sh/v3)",
		Stateful:          false,
		ReadOnly:          !s.allowWrite.Load(),
		Network:           netMode.String(),
		DefaultRead:       "allow",
		IsolateWrites:     s.isolateWrites,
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
	info.SandboxWarning = SandboxDegradationWarning(info.Sandbox, netMode)
	if s.pathGuard != nil {
		info.DefaultRead = s.pathGuard.DefaultRead().String()
		info.SensitiveProtected = len(s.pathGuard.DeniedReadPaths()) > 0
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
