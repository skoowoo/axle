package session

import (
	"context"

	"github.com/skoowoo/axle/runtime"
)

// Optional capability probes consumed by package session (History, Fork,
// Delete, Compact, recall_history). Concrete stores and engines satisfy these
// structurally without importing package session.

// BlobReader is an optional runtime.SessionStore extension for hydrating
// externalized large tool outputs or media blobs on demand during recall_history.
// When maxBytes > 0, implementations should read at most maxBytes bytes rather
// than loading large blobs completely into memory; maxBytes <= 0 reads the full blob.
type BlobReader interface {
	ReadBlob(ref string, maxBytes int) ([]byte, error)
}

// Forker is an optional runtime.SessionStore extension for native session forking.
type Forker interface {
	Fork(ctx context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error)
}

// Deleter is an optional runtime.SessionStore extension for deleting a session
// and its associated archives via session.Delete.
type Deleter interface {
	Delete(sessionID string) error
}

// HistoryReader is an optional runtime.SessionStore extension for loading a
// session's complete chronological timeline across all retained archives and the
// active log while keeping SessionStore.Load bounded to the active log.
type HistoryReader interface {
	LoadHistory(ctx context.Context, sessionID string) ([]runtime.Record, error)
}

// CompactionChecker is an optional runtime.SessionStore extension that reports
// whether a session has compacted history without loading the full log.
type CompactionChecker interface {
	HasCompactedHistory(ctx context.Context, sessionID string) (bool, error)
}

// ManualCompactor is an optional runtime.SessionEngine extension supporting
// explicit user-initiated rolling compaction via session.Compact.
type ManualCompactor interface {
	ManualCompact(ctx context.Context, req runtime.SessionCompactRequest) (string, error)
}
