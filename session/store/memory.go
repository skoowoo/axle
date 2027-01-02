package store

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

// MemoryStore is a thread-safe non-persistent SessionStore kept in RAM
// for in-memory sessions, isolated sub-agents, tests, and NoPersist runs.
type MemoryStore struct {
	mu        sync.RWMutex
	sessions  map[string][]runtime.Record
	compacted map[string]bool
}

// NewMemoryStore returns a thread-safe in-memory SessionStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		sessions:  map[string][]runtime.Record{},
		compacted: map[string]bool{},
	}
}

func (s *MemoryStore) OpenOrCreate(_ context.Context, sessionID string, meta runtime.SessionMeta) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	id, err := validateSessionID(sessionID)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]runtime.Record{}
	}
	if _, ok := s.sessions[id]; !ok {
		headerMeta := make(map[string]any, len(meta.Meta)+3)
		for k, v := range meta.Meta {
			headerMeta[k] = v
		}
		headerMeta[MetaKeySessionID] = id
		headerMeta[MetaKeyCwd] = meta.Cwd
		headerMeta[MetaKeyModel] = meta.Model
		s.sessions[id] = []runtime.Record{{
			ID:        uuid.NewString(),
			Seq:       1,
			Kind:      runtime.RecordMeta,
			CreatedAt: time.Now(),
			Meta:      headerMeta,
		}}
	}
	return id, nil
}

func (s *MemoryStore) Append(_ context.Context, sessionID string, rec runtime.Record) error {
	id, err := validateSessionID(sessionID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = uuid.NewString()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]runtime.Record{}
	}
	if rec.Seq <= 0 {
		rec.Seq = nextRecordSeq(s.sessions[id])
	}
	s.sessions[id] = append(s.sessions[id], rec)
	if rec.Kind == runtime.RecordCompact && strings.TrimSpace(rec.Summary) != "" {
		if s.compacted == nil {
			s.compacted = map[string]bool{}
		}
		s.compacted[id] = true
	}
	return nil
}

func (s *MemoryStore) Load(_ context.Context, sessionID string) ([]runtime.Record, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	recs := s.sessions[id]
	out := make([]runtime.Record, len(recs))
	copy(out, recs)
	return out, nil
}

// HasCompactedHistory reports in O(1) whether sessionID has a non-empty compaction checkpoint.
func (s *MemoryStore) HasCompactedHistory(_ context.Context, sessionID string) (bool, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.compacted[id], nil
}

// Delete removes sessionID and its records from memory, returning fs.ErrNotExist if absent.
func (s *MemoryStore) Delete(sessionID string) error {
	id, err := validateSessionID(sessionID)
	if err != nil {
		return fmt.Errorf("%w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[id]; !ok {
		return fs.ErrNotExist
	}
	delete(s.sessions, id)
	delete(s.compacted, id)
	return nil
}

var _ runtime.SessionStore = (*MemoryStore)(nil)
