package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/agent"
)

// JSONLStore persists each session as an append-only JSONL file.
type JSONLStore struct {
	dir string
	mu  sync.Mutex
}

func NewJSONLStore(dir string) (*JSONLStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &JSONLStore{dir: dir}, nil
}

func (s *JSONLStore) path(sessionID string) string {
	clean := filepath.Base(strings.TrimSpace(sessionID))
	return filepath.Join(s.dir, clean+".jsonl")
}

func (s *JSONLStore) OpenOrCreate(_ context.Context, sessionID string, meta agent.SessionMeta) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(sessionID) == "" {
		sessionID = uuid.NewString()
	}
	p := s.path(sessionID)
	if _, err := os.Stat(p); err == nil {
		return sessionID, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	header := agent.Record{
		ID:        uuid.NewString(),
		Kind:      agent.RecordMeta,
		CreatedAt: time.Now(),
		Meta: map[string]any{
			"sessionId": sessionID,
			"cwd":       meta.Cwd,
			"model":     meta.Model,
		},
	}
	return sessionID, s.appendUnlocked(sessionID, header)
}

func (s *JSONLStore) Append(_ context.Context, sessionID string, rec agent.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendUnlocked(sessionID, rec)
}

func (s *JSONLStore) appendUnlocked(sessionID string, rec agent.Record) error {
	f, err := os.OpenFile(s.path(sessionID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

func (s *JSONLStore) Load(_ context.Context, sessionID string) ([]agent.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, err := os.Open(s.path(sessionID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var out []agent.Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec agent.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, fmt.Errorf("corrupt session %s: %w", sessionID, err)
		}
		out = append(out, rec)
	}
	return out, sc.Err()
}

type SessionSummary struct {
	ID        string    `json:"id"`
	UpdatedAt time.Time `json:"updatedAt"`
	Bytes     int64     `json:"bytes"`
	Preview   string    `json:"preview,omitempty"`
}

func (s *JSONLStore) Delete(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("session id is required")
	}
	return os.Remove(s.path(sessionID))
}

func (s *JSONLStore) LatestSessionID() (string, error) {
	list, err := s.ListSessions()
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "", nil
	}
	return list[0].ID, nil
}

func (s *JSONLStore) ListSessions() ([]SessionSummary, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []SessionSummary
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		out = append(out, SessionSummary{
			ID:        id,
			UpdatedAt: info.ModTime(),
			Bytes:     info.Size(),
			Preview:   s.firstUserPreview(id),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

func (s *JSONLStore) firstUserPreview(sessionID string) string {
	f, err := os.Open(s.path(sessionID))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 4<<20)
	for sc.Scan() {
		var rec agent.Record
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if rec.Kind == agent.RecordMessage && rec.Message != nil && rec.Message.Role == agent.RoleUser {
			text := strings.Join(strings.Fields(rec.Message.Text()), " ")
			r := []rune(text)
			if len(r) > 64 {
				return string(r[:64]) + "…"
			}
			return text
		}
	}
	return ""
}
