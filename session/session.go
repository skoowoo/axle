// Package session is Axle's session timeline & context-window subsystem.
//
// Top-level operations:
//   - history.go:    History / Exists / HasCompactedHistory timeline queries
//   - fork.go:       Fork linear session branching
//   - delete.go:     Delete session removal
//   - compact.go:    Compact manual rolling compaction
//   - recall.go:     recall_history tool for compacted timelines
//   - recall_cue.go: lexical cue reminder after compaction
//   - session.go:    Open assembly helper returning a Store + Engine Bundle
//
// Internal engine subpackages:
//   - session/store:   append-only JSONL persistence, content-addressed blobs,
//     archive rotation, index, and per-session file locking.
//   - session/compact: history projection, triggers, cache-warm/transcript
//     SummaryCompactor, rule fallback compaction, and async pre-compaction.
package session

import (
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
)

// Bundle holds an assembled session persistence store and compaction engine.
type Bundle struct {
	Store  runtime.SessionStore
	Engine runtime.SessionEngine
}

// Open constructs a persistent JSONL store at dir (or an in-memory
// runtime.EphemeralStore when dir is empty) paired with compact.DefaultEngine.
// compactOpts override the default trigger and summary compactor.
func Open(dir string, storeOpts []store.JSONLStoreOption, compactOpts ...compact.Option) (*Bundle, error) {
	var st runtime.SessionStore
	if dir != "" {
		jsonl, err := store.NewJSONLStore(dir, storeOpts...)
		if err != nil {
			return nil, err
		}
		st = jsonl
	} else {
		st = runtime.NewEphemeralStore()
	}
	return &Bundle{
		Store:  st,
		Engine: compact.DefaultEngine(compactOpts...),
	}, nil
}

var (
	_ BlobReader        = (*store.JSONLStore)(nil)
	_ Deleter           = (*store.JSONLStore)(nil)
	_ Deleter           = (*runtime.EphemeralStore)(nil)
	_ Forker            = (*store.JSONLStore)(nil)
	_ HistoryReader     = (*store.JSONLStore)(nil)
	_ CompactionChecker = (*store.JSONLStore)(nil)
	_ CompactionChecker = (*runtime.EphemeralStore)(nil)
	_ ManualCompactor   = (*compact.Engine)(nil)
)
