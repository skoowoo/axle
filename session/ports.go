package session

import (
	"context"

	"github.com/skoowoo/axle/runtime"
)

// BlobReader is an optional runtime.SessionStore extension for hydrating
// externalized large tool outputs or media blobs on demand during recall_history.
type BlobReader interface {
	ReadBlob(ref string, maxBytes int) ([]byte, error)
}

// Forker is an optional runtime.SessionStore extension for native session forking.
type Forker interface {
	Fork(ctx context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error)
}

// Deleter is an optional runtime.SessionStore extension for deleting a session.
type Deleter interface {
	Delete(sessionID string) error
}

// HistoryReader is an optional runtime.SessionStore extension for loading a
// session's complete chronological timeline across archives and the active log.
type HistoryReader interface {
	LoadHistory(ctx context.Context, sessionID string) ([]runtime.Record, error)
}

// CompactionChecker is an optional runtime.SessionStore extension reporting
// whether a session has compacted history without loading the full log.
type CompactionChecker interface {
	HasCompactedHistory(ctx context.Context, sessionID string) (bool, error)
}

// Engine is the compaction & history projection contract used by Service.
// *CompactionEngine implements Engine, AsyncEngine, and ManualCompactor directly.
type Engine interface {
	Project(ctx context.Context, records []runtime.Record) ([]runtime.Message, error)
	MaybeCompact(ctx context.Context, req CompactRequest) ([]runtime.Record, *runtime.Usage, error)
	ForceCompact(ctx context.Context, req CompactRequest, reason string) ([]runtime.Record, *runtime.Usage, error)
}

// AsyncEngine is an optional Engine capability for background pre-compaction.
type AsyncEngine interface {
	ScheduleAsync(ctx context.Context, req CompactRequest)
	CancelAsync(sessionID string)
	SetAsync(enabled bool)
}

// StagedAsyncEngine is an optional AsyncEngine extension supporting parallel
// background compaction with deferred commit when a session turn completes.
type StagedAsyncEngine interface {
	AsyncEngine
	FlushStaged(ctx context.Context, req CompactRequest) ([]runtime.Record, *runtime.Usage, error)
	TryFlushStaged(ctx context.Context, req CompactRequest) bool
}

// ManualCompactor is an optional Engine extension supporting explicit manual compaction.
type ManualCompactor interface {
	ManualCompact(ctx context.Context, req CompactRequest) (string, error)
}
