package mcpclient

import (
	"context"
	"fmt"
	"sync"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/runtime"
)

// WithServers returns an axle.Option that connects to MCP servers during
// axle.Open, registers their tools on the Agent, forwards progress
// notifications to the Harness EventSink, and closes all connections
// automatically on Harness.Close(). Optional onReady callbacks receive the
// connected *Manager (e.g. to inspect Statuses() or FailedStatuses()).
func WithServers(servers []ServerConfig, opts ConnectOptions, onReady ...func(*Manager)) axle.Option {
	return func(ctx context.Context, oc *axle.OpenContext) error {
		if len(servers) == 0 {
			return nil
		}
		mcpOpts := opts
		if mcpOpts.OnProgress == nil && oc.Sink() != nil {
			sink := oc.Sink()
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
		oc.AddToolSources(mgr)
		oc.OnClose(func() error {
			mgr.Close()
			return nil
		})
		for _, fn := range onReady {
			if fn != nil {
				fn(mgr)
			}
		}
		return nil
	}
}
