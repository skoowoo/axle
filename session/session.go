// Package session is Axle's autonomous session timeline, compaction, and
// history-recall subsystem.
package session

import (
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

var (
	_ runtime.Conversation = (*Conversation)(nil)
	_ runtime.Compactor    = (*Conversation)(nil)
	_ runtime.Checkpointer = (*Conversation)(nil)
	_ BlobReader           = (*store.JSONLStore)(nil)
	_ Deleter              = (*store.JSONLStore)(nil)
	_ Deleter              = (*store.MemoryStore)(nil)
	_ Forker               = (*store.JSONLStore)(nil)
	_ HistoryReader        = (*store.JSONLStore)(nil)
	_ CompactionChecker    = (*store.JSONLStore)(nil)
	_ CompactionChecker    = (*store.MemoryStore)(nil)
	_ ManualCompactor      = (*CompactionEngine)(nil)
	_ Engine               = (*CompactionEngine)(nil)
	_ AsyncEngine          = (*CompactionEngine)(nil)
	_ StagedAsyncEngine    = (*CompactionEngine)(nil)
)
