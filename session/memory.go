package session

import "github.com/skoowoo/axle/runtime"

// MemoryStore is an alias for runtime.MemorySessionStore so callers importing
// package session share the single in-memory implementation.
type MemoryStore = runtime.MemorySessionStore

// NewMemoryStore returns a thread-safe in-memory runtime.SessionStore.
func NewMemoryStore() *MemoryStore {
	return runtime.NewMemorySessionStore()
}
