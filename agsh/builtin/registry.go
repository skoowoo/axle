// Package builtin provides the extension point for pure-Go in-process commands
// (e.g., fast built-in ls/cat/head/tail/wc/rg in M2) that bypass fork/exec overhead.
package builtin

import (
	"context"
	"io"
	"slices"
)

// IO carries the standard streams and execution context for an in-process builtin.
type IO struct {
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string
}

// Func executes a registered in-process command and returns a POSIX exit code (0..255).
type Func func(ctx context.Context, io IO, args []string) (exitCode uint8, err error)

// Registry maps command names to pure-Go implementations with O(1) lookup.
// It is immutable once sealed or safe for concurrent reads after setup.
type Registry struct {
	handlers map[string]Func
}

// NewRegistry creates an empty builtin command registry.
func NewRegistry() *Registry {
	return &Registry{handlers: make(map[string]Func)}
}

// Register binds a command name (e.g. "ls", "cat") to fn.
func (r *Registry) Register(name string, fn Func) {
	if r == nil || name == "" || fn == nil {
		return
	}
	r.handlers[name] = fn
}

// Lookup returns the registered handler for name, if any.
func (r *Registry) Lookup(name string) (Func, bool) {
	if r == nil || len(r.handlers) == 0 {
		return nil, false
	}
	fn, ok := r.handlers[name]
	return fn, ok
}

// Names returns a sorted slice of registered builtin command names.
func (r *Registry) Names() []string {
	if r == nil || len(r.handlers) == 0 {
		return nil
	}
	names := make([]string, 0, len(r.handlers))
	for name := range r.handlers {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
