package runtime

import "context"

// Host assembly contracts shared across extension packages and the assembly root.
// The agent loop never calls these.

// ExtensionRegistrar is passed to optional Extension modules during harness
// assembly to attach dynamic ToolSources and lifecycle cleanup without pulling
// optional dependencies into the assembly root or making extensions import it.
type ExtensionRegistrar interface {
	Cwd() string
	Sink() EventSink
	AddToolSources(sources ...ToolSource)
	OnClose(fn func() error)
}

// Extension attaches optional external capabilities (such as MCP servers) to a
// harness with automatic cleanup on Close and failure rollback.
type Extension interface {
	Install(ctx context.Context, r ExtensionRegistrar) error
}

// ExtensionFunc adapts a function to Extension.
type ExtensionFunc func(ctx context.Context, r ExtensionRegistrar) error

func (f ExtensionFunc) Install(ctx context.Context, r ExtensionRegistrar) error {
	return f(ctx, r)
}
