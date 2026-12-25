//go:build !darwin

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

// Seatbelt stub on non-macOS hosts.
type Seatbelt struct{}

func (Seatbelt) Capabilities() Capabilities {
	return Capabilities{
		Name:      "seatbelt",
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Available: false,
		Enforcing: false,
		Detail:    "macOS only",
	}
}

func (Seatbelt) WrapCommand(_ context.Context, _ *exec.Cmd, _ Profile) (*exec.Cmd, error) {
	return nil, fmt.Errorf("seatbelt sandbox is only supported on darwin")
}
