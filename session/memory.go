package session

import "github.com/skoowoo/axle/runtime"

// MemoryStore is a thread-safe in-memory runtime.SessionStore.
type MemoryStore = runtime.MemoryStore

// NewMemoryStore returns a thread-safe in-memory runtime.SessionStore.
func NewMemoryStore() *MemoryStore {
	return runtime.NewMemoryStore()
}
