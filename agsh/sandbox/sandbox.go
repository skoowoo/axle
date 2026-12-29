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
// The zero value (NetworkAll) permits unrestricted network access.
type NetworkMode uint8

const (
	// NetworkAll permits unrestricted network access (default).
	NetworkAll NetworkMode = iota
	// NetworkLocalhost allows loopback (localhost / 127.0.0.1 / ::1) traffic only.
	NetworkLocalhost
	// NetworkNone blocks all IP network access.
	NetworkNone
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

// UnmarshalJSON decodes a lowercase JSON string into NetworkMode.
func (m *NetworkMode) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	nm, ok := ParseNetworkMode(s)
	if !ok {
		return fmt.Errorf("invalid network mode %q", s)
	}
	*m = nm
	return nil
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
	WorkspaceRoot    string
	Dir              string
	AllowWrite       bool
	ReadablePaths    []string // extra readable paths when DefaultReadDeny is true
	WritablePaths    []string // extra writable paths when AllowWrite is true
	DenyTempWrite    bool     // if false (default), AllowWrite also permits os.TempDir() / /tmp
	DenyCacheWrite   bool     // if false (default), AllowWrite also permits OS user cache dirs (os.UserCacheDir / ~/.cache)
	DefaultReadDeny  bool     // when true, reads outside WorkspaceRoot + ReadablePaths + system dirs are denied
	DeniedReadPaths  []string // explicit read-denied paths
	DeniedWritePaths []string // explicit write-denied paths (e.g. .git/hooks, .git/config)
	Network          NetworkMode
	Env              []string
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
	ScrubEnvAvailable bool           `json:"scrub_env_available"`
}

// Doctor probes all known sandbox backends on the current host and produces a
// structured diagnostic report.
func Doctor() DoctorReport {
	seatbeltCaps := Seatbelt{}.Capabilities()
	landlockCaps := Landlock{}.Capabilities()
	active := Auto().Capabilities()

	return DoctorReport{
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		Recommended:       active.Name,
		Active:            active,
		Backends:          []Capabilities{seatbeltCaps, landlockCaps},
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
		sb := Seatbelt{}
		caps := sb.Capabilities()
		if !caps.Available || !caps.Enforcing {
			return nil, fmt.Errorf("seatbelt sandbox unavailable: %s", caps.Detail)
		}
		return sb, nil
	case "landlock":
		sb := Landlock{}
		caps := sb.Capabilities()
		if !caps.Available || !caps.Enforcing {
			return nil, fmt.Errorf("landlock sandbox unavailable: %s", caps.Detail)
		}
		return sb, nil
	default:
		return nil, fmt.Errorf("unknown sandbox backend %q (want auto|strict|seatbelt|landlock|off)", name)
	}
}

// defaultCacheDirs returns the OS-standard user cache directories and Go cache
// locations (os.UserCacheDir(), $XDG_CACHE_HOME, ~/.cache, $GOCACHE, $GOMODCACHE
// / $GOPATH/pkg/mod / ~/go/pkg/mod) so standard toolchains work smoothly under
// Seatbelt and Landlock without spurious EPERM errors on cache lock/stat files.
func defaultCacheDirs() []string {
	var out []string
	seen := make(map[string]struct{}, 6)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		c := filepath.Clean(p)
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	if dir, err := os.UserCacheDir(); err == nil {
		add(dir)
	}
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		add(xdg)
	}
	home, homeErr := os.UserHomeDir()
	if homeErr == nil && home != "" {
		add(filepath.Join(home, ".cache"))
	}
	if gocache := os.Getenv("GOCACHE"); gocache != "" {
		add(gocache)
	}
	if gomod := os.Getenv("GOMODCACHE"); gomod != "" {
		add(gomod)
	} else if gopath := os.Getenv("GOPATH"); gopath != "" {
		for _, gp := range filepath.SplitList(gopath) {
			if gp = strings.TrimSpace(gp); gp != "" {
				add(filepath.Join(gp, "pkg", "mod"))
			}
		}
	} else if homeErr == nil && home != "" {
		add(filepath.Join(home, "go", "pkg", "mod"))
	}
	return out
}
