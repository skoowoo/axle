package runtime

import "context"

// ExtensionRegistrar is passed to optional Extension modules during harness
// assembly to attach dynamic ToolSources and lifecycle cleanup.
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

type ExtensionFunc func(ctx context.Context, r ExtensionRegistrar) error

func (f ExtensionFunc) Install(ctx context.Context, r ExtensionRegistrar) error {
	return f(ctx, r)
}
