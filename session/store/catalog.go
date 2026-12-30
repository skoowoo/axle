package store

import (
	"context"

	"github.com/skoowoo/axle/runtime"
)

// Catalog is the host-facing session directory used by CLI, TUI, and ACP:
// list, resolve, rename, and delete persisted sessions.
type Catalog interface {
	List() ([]SessionInfo, error)
	Rename(ctx context.Context, sessionID, title string) error
	Delete(sessionID string) error
	ResolveID(prefix string) (string, error)
	LatestID() (string, error)
}

// Directory is the host-facing session persistence port: catalog operations
// plus the store and full-history methods needed to inspect and fork sessions.
type Directory interface {
	Catalog
	runtime.SessionStore
	LoadHistory(ctx context.Context, sessionID string) ([]runtime.Record, error)
}

var (
	_ Catalog   = (*JSONLStore)(nil)
	_ Directory = (*JSONLStore)(nil)
)
