package session

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

// MemoryStore is a thread-safe in-memory runtime.SessionStore.
type MemoryStore struct {
	mu       sync.RWMutex
	sessions map[string][]runtime.Record
}

// NewMemoryStore returns a thread-safe in-memory runtime.SessionStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{sessions: map[string][]runtime.Record{}}
}

func (m *MemoryStore) OpenOrCreate(_ context.Context, sessionID string, _ runtime.SessionMeta) (string, error) {
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[sessionID]; !ok {
		m.sessions[sessionID] = nil
	}
	return sessionID, nil
}

func (m *MemoryStore) Append(_ context.Context, sessionID string, rec runtime.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[sessionID] = append(m.sessions[sessionID], rec)
	return nil
}

func (m *MemoryStore) Load(_ context.Context, sessionID string) ([]runtime.Record, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	recs := m.sessions[sessionID]
	out := make([]runtime.Record, len(recs))
	copy(out, recs)
	return out, nil
}
