// Package sandbox provides OS-level process isolation for agsh external commands,
// including macOS Seatbelt (sandbox-exec), Linux Landlock LSM, and environment
// secret scrubbing.
package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// NetworkMode controls outbound/inbound network access for sandboxed child processes.
type NetworkMode uint8

const (
	// NetworkNone blocks all IP network access (default in safe/readonly/allowlist modes).
	NetworkNone NetworkMode = iota
	// NetworkLocalhost allows loopback (localhost / 127.0.0.1 / ::1) traffic only.
	NetworkLocalhost
	// NetworkAll permits unrestricted network access.
	NetworkAll
)

func (m NetworkMode) String() string {
	switch m {
	case NetworkNone:
		return "none"
	case NetworkLocalhost:
		return "localhost"
	case NetworkAll:
		return "all"
	default:
		return "unknown"
	}
}

// MarshalJSON encodes NetworkMode as a lowercase JSON string.
func (m NetworkMode) MarshalJSON() ([]byte, error) {
	return []byte(`"` + m.String() + `"`), nil
}

// ParseNetworkMode parses "none", "localhost", or "all".
func ParseNetworkMode(s string) (NetworkMode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none", "off", "disabled":
		return NetworkNone, true
	case "localhost", "local", "loopback":
		return NetworkLocalhost, true
	case "all", "full", "allow":
		return NetworkAll, true
	default:
		return NetworkNone, false
	}
}

// Profile describes the requested OS sandbox constraints for a child process.
type Profile struct {
	WorkspaceRoot   string
	Dir             string
	AllowWrite      bool
	WritablePaths   []string
	RestrictReads   bool
	DeniedReadPaths []string
	ProtectGitHooks bool
	Network         NetworkMode
	Env             []string
}

// Capabilities advertises what an OS sandbox backend supports on the current host.
type Capabilities struct {
	Name         string `json:"name"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Available    bool   `json:"available"`
	Enforcing    bool   `json:"enforcing"`
	FSReadLimit  bool   `json:"fs_read_limit"`
	FSWriteLimit bool   `json:"fs_write_limit"`
	NetworkLimit bool   `json:"network_limit"`
	Detail       string `json:"detail,omitempty"`
}

// Sandbox wraps external command execution in an OS-enforced isolation boundary.
type Sandbox interface {
	Capabilities() Capabilities
	// WrapCommand transforms an exec.Cmd before Start() (e.g., wrapping in
	// sandbox-exec on macOS or the Landlock trampoline on Linux).
	WrapCommand(ctx context.Context, cmd *exec.Cmd, profile Profile) (*exec.Cmd, error)
}

// Noop is a pass-through Sandbox used when OS-level sandboxing is disabled.
type Noop struct {
	reason string
}

func (n Noop) Capabilities() Capabilities {
	detail := n.reason
	if detail == "" {
		detail = "OS sandboxing disabled"
	}
	return Capabilities{
		Name:      "noop",
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Available: true,
		Enforcing: false,
		Detail:    detail,
	}
}

func (Noop) WrapCommand(_ context.Context, cmd *exec.Cmd, _ Profile) (*exec.Cmd, error) {
	return cmd, nil
}

// DoctorReport summarizes host OS sandbox capabilities for `agsh doctor`.
type DoctorReport struct {
	OS                string         `json:"os"`
	Arch              string         `json:"arch"`
	Recommended       string         `json:"recommended"`
	Active            Capabilities   `json:"active"`
	Backends          []Capabilities `json:"backends"`
	DeniedReadPaths   []string       `json:"denied_read_paths"`
	ScrubEnvAvailable bool           `json:"scrub_env_available"`
}

// Doctor probes all known sandbox backends on the current host and produces a
// structured diagnostic report.
func Doctor() DoctorReport {
	seatbeltCaps := NewSeatbelt().Capabilities()
	landlockCaps := NewLandlock().Capabilities()
	active := Auto().Capabilities()

	return DoctorReport{
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		Recommended:       active.Name,
		Active:            active,
		Backends:          []Capabilities{seatbeltCaps, landlockCaps},
		DeniedReadPaths:   DefaultDeniedReadPaths(),
		ScrubEnvAvailable: true,
	}
}

// Resolve selects a Sandbox backend by name:
//   - "off" / "none" / "noop": returns Noop
//   - "auto": returns the best available enforcing backend on this host, falling back to Noop
//   - "strict": returns the best available enforcing backend, or an error if none is available
//   - "seatbelt": requires macOS Seatbelt, or returns an error if unavailable
//   - "landlock": requires Linux Landlock, or returns an error if unavailable
func Resolve(name string) (Sandbox, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "off", "none", "noop":
		return Noop{}, nil
	case "auto":
		return Auto(), nil
	case "strict":
		sb := Auto()
		caps := sb.Capabilities()
		if !caps.Enforcing {
			return nil, fmt.Errorf("strict sandbox requested, but no enforcing OS sandbox is available on %s/%s (%s)",
				runtime.GOOS, runtime.GOARCH, caps.Detail)
		}
		return sb, nil
	case "seatbelt":
		sb := NewSeatbelt()
		caps := sb.Capabilities()
		if !caps.Available || !caps.Enforcing {
			return nil, fmt.Errorf("seatbelt sandbox unavailable: %s", caps.Detail)
		}
		return sb, nil
	case "landlock":
		sb := NewLandlock()
		caps := sb.Capabilities()
		if !caps.Available || !caps.Enforcing {
			return nil, fmt.Errorf("landlock sandbox unavailable: %s", caps.Detail)
		}
		return sb, nil
	default:
		return nil, fmt.Errorf("unknown sandbox backend %q (want auto|strict|seatbelt|landlock|off)", name)
	}
}

// DefaultDeniedReadPaths returns sensitive credential/key locations blocked by
// OS sandboxes by default.
func DefaultDeniedReadPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	rels := []string{
		".ssh",
		".gnupg",
		".aws",
		".kube",
		".netrc",
		".npmrc",
		".pypirc",
		".docker/config.json",
		".config/gh",
		".config/gcloud",
	}
	if runtime.GOOS == "darwin" {
		rels = append(rels, "Library/Keychains")
	}
	out := make([]string, 0, len(rels))
	for _, r := range rels {
		out = append(out, filepath.Clean(filepath.Join(home, r)))
	}
	return out
}
