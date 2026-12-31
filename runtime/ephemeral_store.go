package runtime

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// EphemeralStore is a thread-safe non-persistent SessionStore kept in RAM
// for in-memory agents, isolated sub-agents, tests, and NoPersist runs.
type EphemeralStore struct {
	mu        sync.RWMutex
	sessions  map[string][]Record
	compacted map[string]bool
}

// NewEphemeralStore returns a thread-safe non-persistent SessionStore.
func NewEphemeralStore() *EphemeralStore {
	return &EphemeralStore{
		sessions:  map[string][]Record{},
		compacted: map[string]bool{},
	}
}

func (s *EphemeralStore) OpenOrCreate(_ context.Context, sessionID string, _ SessionMeta) (string, error) {
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]Record{}
	}
	if _, ok := s.sessions[sessionID]; !ok {
		s.sessions[sessionID] = nil
	}
	return sessionID, nil
}

func (s *EphemeralStore) Append(_ context.Context, sessionID string, rec Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]Record{}
	}
	s.sessions[sessionID] = append(s.sessions[sessionID], rec)
	if rec.Kind == RecordCompact && strings.TrimSpace(rec.Summary) != "" {
		if s.compacted == nil {
			s.compacted = map[string]bool{}
		}
		s.compacted[sessionID] = true
	}
	return nil
}

func (s *EphemeralStore) Load(_ context.Context, sessionID string) ([]Record, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	recs := s.sessions[sessionID]
	out := make([]Record, len(recs))
	copy(out, recs)
	return out, nil
}

// HasCompactedHistory reports in O(1) whether sessionID has a non-empty compaction checkpoint.
func (s *EphemeralStore) HasCompactedHistory(_ context.Context, sessionID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.compacted[sessionID], nil
}

// Delete removes sessionID and its records from memory, returning fs.ErrNotExist if absent.
func (s *EphemeralStore) Delete(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("runtime: session id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[sessionID]; !ok {
		return fs.ErrNotExist
	}
	delete(s.sessions, sessionID)
	delete(s.compacted, sessionID)
	return nil
}

var _ SessionStore = (*EphemeralStore)(nil)
