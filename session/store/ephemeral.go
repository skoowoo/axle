package store

import (
	"context"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

// EphemeralStore is a thread-safe non-persistent SessionStore kept in RAM
// for isolated sub-agents, tests, and NoPersist runs.
type EphemeralStore struct {
	mu        sync.RWMutex
	sessions  map[string][]runtime.Record
	compacted map[string]bool
}

// NewEphemeralStore returns a thread-safe non-persistent SessionStore.
func NewEphemeralStore() *EphemeralStore {
	return &EphemeralStore{
		sessions:  map[string][]runtime.Record{},
		compacted: map[string]bool{},
	}
}

func (s *EphemeralStore) OpenOrCreate(_ context.Context, sessionID string, _ runtime.SessionMeta) (string, error) {
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]runtime.Record{}
	}
	if _, ok := s.sessions[sessionID]; !ok {
		s.sessions[sessionID] = nil
	}
	return sessionID, nil
}

func (s *EphemeralStore) Append(_ context.Context, sessionID string, rec runtime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]runtime.Record{}
	}
	s.sessions[sessionID] = append(s.sessions[sessionID], rec)
	if rec.Kind == runtime.RecordCompact && strings.TrimSpace(rec.Summary) != "" {
		if s.compacted == nil {
			s.compacted = map[string]bool{}
		}
		s.compacted[sessionID] = true
	}
	return nil
}

func (s *EphemeralStore) Load(_ context.Context, sessionID string) ([]runtime.Record, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	recs := s.sessions[sessionID]
	out := make([]runtime.Record, len(recs))
	copy(out, recs)
	return out, nil
}

// HasCompactedHistory reports in O(1) whether sessionID has a non-empty compaction checkpoint.
func (s *EphemeralStore) HasCompactedHistory(_ context.Context, sessionID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.compacted[sessionID], nil
}

var (
	_ runtime.SessionStore = (*EphemeralStore)(nil)
)
