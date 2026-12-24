//go:build darwin

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

const seatbeltBin = "/usr/bin/sandbox-exec"

var (
	seatbeltProbeOnce sync.Once
	seatbeltCaps      Capabilities
)

// Seatbelt isolates child processes on macOS using /usr/bin/sandbox-exec.
type Seatbelt struct{}

// NewSeatbelt returns a macOS Seatbelt sandbox backend.
func NewSeatbelt() Sandbox {
	return Seatbelt{}
}

// Auto selects Seatbelt on macOS if available and enforcing, otherwise falls back to Noop.
func Auto() Sandbox {
	sb := Seatbelt{}
	caps := sb.Capabilities()
	if caps.Available && caps.Enforcing {
		return sb
	}
	return Noop{reason: caps.Detail}
}

// Capabilities probes whether /usr/bin/sandbox-exec is present and permitted to
// apply profiles in the current environment (detecting nested sandbox contexts).
func (Seatbelt) Capabilities() Capabilities {
	seatbeltProbeOnce.Do(func() {
		seatbeltCaps = probeSeatbelt()
	})
	return seatbeltCaps
}

func probeSeatbelt() Capabilities {
	base := Capabilities{
		Name: "seatbelt",
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
	}
	if _, err := exec.LookPath(seatbeltBin); err != nil {
		base.Detail = "sandbox-exec binary not found"
		return base
	}
	out, err := exec.Command(seatbeltBin, "-p", "(version 1)(allow default)", "/usr/bin/true").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		base.Detail = fmt.Sprintf("sandbox-exec present but cannot apply profile (%s)", msg)
		return base
	}
	base.Available = true
	base.Enforcing = true
	base.FSReadLimit = true
	base.FSWriteLimit = true
	base.NetworkLimit = true
	base.Detail = "available (" + seatbeltBin + ")"
	return base
}

// WrapCommand rewrites cmd to execute inside /usr/bin/sandbox-exec with a
// dynamically compiled SBPL profile.
func (Seatbelt) WrapCommand(ctx context.Context, cmd *exec.Cmd, profile Profile) (*exec.Cmd, error) {
	sbpl, err := CompileSeatbeltProfile(profile)
	if err != nil {
		return nil, err
	}

	targetPath := cmd.Path
	if targetPath == "" && len(cmd.Args) > 0 {
		targetPath = cmd.Args[0]
	}

	// Build: /usr/bin/sandbox-exec -p <sbpl> -- <targetPath> <args[1:]...>
	wrappedArgs := make([]string, 0, 4+len(cmd.Args))
	wrappedArgs = append(wrappedArgs, "-p", sbpl, "--", targetPath)
	if len(cmd.Args) > 1 {
		wrappedArgs = append(wrappedArgs, cmd.Args[1:]...)
	}

	wrapped := exec.CommandContext(ctx, seatbeltBin, wrappedArgs...)
	wrapped.Dir = cmd.Dir
	wrapped.Env = cmd.Env
	wrapped.Stdin = cmd.Stdin
	wrapped.Stdout = cmd.Stdout
	wrapped.Stderr = cmd.Stderr
	wrapped.SysProcAttr = cmd.SysProcAttr
	wrapped.Cancel = cmd.Cancel
	wrapped.WaitDelay = cmd.WaitDelay
	return wrapped, nil
}
