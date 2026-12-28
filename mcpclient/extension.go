package mcpclient

import (
	"context"
	"fmt"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

// WithServers returns a runtime.Extension that connects to MCP servers during
// harness assembly, registers their tools on the Agent, forwards progress
// notifications to the EventSink, and closes all connections automatically on
// Close(). Optional onReady callbacks receive the connected *Manager.
func WithServers(servers []ServerConfig, opts ConnectOptions, onReady ...func(*Manager)) runtime.Extension {
	return runtime.ExtensionFunc(func(ctx context.Context, r runtime.ExtensionRegistrar) error {
		if len(servers) == 0 {
			return nil
		}
		mcpOpts := opts
		if mcpOpts.OnProgress == nil && r.Sink() != nil {
			sink := r.Sink()
			var emitMu sync.Mutex
			mcpOpts.OnProgress = func(server string, progress, total float64, message string) {
				status := fmt.Sprintf("mcp:%s %.0f/%.0f", server, progress, total)
				if message != "" {
					status += " " + message
				}
				emitMu.Lock()
				defer emitMu.Unlock()
				sink.Emit(runtime.Event{Type: runtime.EventStatus, Status: status})
			}
		}
		mgr, err := Connect(ctx, mcpOpts.ClientVersion, servers, mcpOpts)
		if err != nil {
			return err
		}
		r.AddToolSources(mgr)
		r.OnClose(func() error {
			mgr.Close()
			return nil
		})
		for _, fn := range onReady {
			if fn != nil {
				fn(mgr)
			}
		}
		return nil
	})
}
