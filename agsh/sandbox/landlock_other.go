//go:build !linux

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

// Landlock stub on non-Linux hosts.
type Landlock struct {
	TrampolinePath string
}

// NewLandlock returns a Landlock backend (unavailable on non-Linux hosts).
func NewLandlock() Sandbox {
	return Landlock{}
}

func (Landlock) Capabilities() Capabilities {
	return Capabilities{
		Name:      "landlock",
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Available: false,
		Enforcing: false,
		Detail:    "Linux 5.13+ only",
	}
}

func (Landlock) WrapCommand(_ context.Context, _ *exec.Cmd, _ Profile) (*exec.Cmd, error) {
	return nil, fmt.Errorf("landlock sandbox is only supported on linux")
}

// MaybeRunTrampoline is a no-op on non-Linux hosts.
func MaybeRunTrampoline() {}
