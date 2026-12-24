//go:build !darwin && !linux

package sandbox

import "runtime"

// Auto returns Noop on platforms without a native OS sandbox backend.
func Auto() Sandbox {
	return Noop{reason: "no native OS sandbox backend for " + runtime.GOOS}
}
