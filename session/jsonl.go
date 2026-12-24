package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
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

func (s *JSONLStore) OpenOrCreate(_ context.Context, sessionID string, meta runtime.SessionMeta) (string, error) {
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

	header := runtime.Record{
		ID:        uuid.NewString(),
		Kind:      runtime.RecordMeta,
		CreatedAt: time.Now(),
		Meta: map[string]any{
			"sessionId": sessionID,
			"cwd":       meta.Cwd,
			"model":     meta.Model,
		},
	}
	return sessionID, s.appendUnlocked(sessionID, header)
}

func (s *JSONLStore) Append(_ context.Context, sessionID string, rec runtime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendUnlocked(sessionID, rec)
}

func (s *JSONLStore) appendUnlocked(sessionID string, rec runtime.Record) error {
	f, err := os.OpenFile(s.path(sessionID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return err
	}
	defer unlockFile(f)
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

func (s *JSONLStore) Load(_ context.Context, sessionID string) ([]runtime.Record, error) {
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
	if err := lockFile(f); err != nil {
		return nil, err
	}
	defer unlockFile(f)

	var out []runtime.Record
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		lineBytes, err := r.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := bytes.TrimSpace(lineBytes)
			if len(line) > 0 {
				var rec runtime.Record
				if uerr := json.Unmarshal(line, &rec); uerr != nil {
					return nil, fmt.Errorf("corrupt session %s: %w", sessionID, uerr)
				}
				out = append(out, rec)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Repair drops any unparseable lines (e.g. a truncated trailing line after a crash)
// and rewrites the session file atomically, returning how many lines were removed.
func (s *JSONLStore) Repair(sessionID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p := s.path(sessionID)
	data, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	var kept [][]byte
	dropped := 0
	for _, raw := range bytes.Split(data, []byte{'\n'}) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		var rec runtime.Record
		if json.Unmarshal(line, &rec) != nil {
			dropped++
			continue
		}
		kept = append(kept, line)
	}
	if dropped == 0 {
		return 0, nil
	}
	var out bytes.Buffer
	for _, line := range kept {
		out.Write(line)
		out.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(s.dir, ".axle-repair-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(out.Bytes()); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	return dropped, os.Rename(tmpName, p)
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
	r := bufio.NewReaderSize(f, 16*1024)
	for {
		lineBytes, err := r.ReadBytes('\n')
		if len(lineBytes) > 0 {
			var rec runtime.Record
			if json.Unmarshal(bytes.TrimSpace(lineBytes), &rec) == nil {
				if rec.Kind == runtime.RecordMessage && rec.Message != nil && rec.Message.Role == runtime.RoleUser {
					text := strings.Join(strings.Fields(rec.Message.Text()), " ")
					runes := []rune(text)
					if len(runes) > 64 {
						return string(runes[:64]) + "…"
					}
					return text
				}
			}
		}
		if err != nil {
			break
		}
	}
	return ""
}
