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

var (
	ErrSessionNotFound    = errors.New("session not found")
	ErrAmbiguousSessionID = errors.New("ambiguous session prefix")
)

// JSONLStore persists each session as an append-only linear JSONL log with
// externalized content-addressed blobs (blobs/<sha256>) and a self-healing
// metadata index (index.json).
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
		Seq:       1,
		Kind:      runtime.RecordMeta,
		CreatedAt: time.Now(),
		Meta: map[string]any{
			"sessionId": sessionID,
			"cwd":       meta.Cwd,
			"model":     meta.Model,
		},
	}
	if err := s.appendUnlocked(sessionID, header); err != nil {
		return "", err
	}
	s.updateIndexForRecordUnlocked(sessionID, header)
	return sessionID, nil
}

func (s *JSONLStore) Append(_ context.Context, sessionID string, rec runtime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = uuid.NewString()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now()
	}
	if rec.Seq <= 0 {
		rec.Seq = s.nextSeqUnlocked(sessionID)
	}
	ext, err := s.externalizeRecord(rec)
	if err != nil {
		return err
	}
	if err := s.appendUnlocked(sessionID, ext); err != nil {
		return err
	}
	s.updateIndexForRecordUnlocked(sessionID, ext)
	return nil
}

func (s *JSONLStore) nextSeqUnlocked(sessionID string) int64 {
	f, err := os.Open(s.path(sessionID))
	if err != nil {
		return 1
	}
	defer f.Close()
	var count int64
	var maxSeq int64
	r := bufio.NewReaderSize(f, 32*1024)
	for {
		lineBytes, err := r.ReadBytes('\n')
		if len(lineBytes) > 0 {
			trimmed := bytes.TrimSpace(lineBytes)
			if len(trimmed) > 0 {
				count++
				var head struct {
					Seq int64 `json:"seq"`
				}
				if json.Unmarshal(trimmed, &head) == nil && head.Seq > maxSeq {
					maxSeq = head.Seq
				}
			}
		}
		if err != nil {
			break
		}
	}
	if maxSeq >= count {
		return maxSeq + 1
	}
	return count + 1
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
	return s.loadUnlocked(sessionID, true)
}

func (s *JSONLStore) loadUnlocked(sessionID string, hydrate bool) ([]runtime.Record, error) {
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
				if rec.Seq == 0 {
					rec.Seq = int64(len(out) + 1)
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
	if hydrate {
		s.hydrateActiveWindow(out)
	}
	return out, nil
}

// Rename sets a human-friendly title on a session (appending a RecordMeta entry and updating index.json).
func (s *JSONLStore) Rename(_ context.Context, sessionID, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return errors.New("session title is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(s.path(sessionID)); err != nil {
		return fmt.Errorf("session %q not found", sessionID)
	}
	rec := runtime.Record{
		ID:        uuid.NewString(),
		Seq:       s.nextSeqUnlocked(sessionID),
		Kind:      runtime.RecordMeta,
		CreatedAt: time.Now(),
		Meta:      map[string]any{"title": title},
	}
	if err := s.appendUnlocked(sessionID, rec); err != nil {
		return err
	}
	s.updateIndexForRecordUnlocked(sessionID, rec)
	return nil
}

// Rewind appends a RecordRewind rolling the active timeline back to targetRecordID.
// The log stays append-only so history remains auditable.
func (s *JSONLStore) Rewind(_ context.Context, sessionID, targetRecordID string) error {
	targetRecordID = strings.TrimSpace(targetRecordID)
	s.mu.Lock()
	defer s.mu.Unlock()

	recs, err := s.loadUnlocked(sessionID, false)
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return fmt.Errorf("session %q not found", sessionID)
	}
	if targetRecordID != "" {
		eff := runtime.EffectiveRecords(recs)
		idx, rerr := runtime.ResolveRecordID(eff, targetRecordID)
		if rerr != nil {
			return fmt.Errorf("session %q: %w", sessionID, rerr)
		}
		targetRecordID = eff[idx].ID
	}
	rec := runtime.Record{
		ID:        uuid.NewString(),
		Seq:       int64(len(recs) + 1),
		Kind:      runtime.RecordRewind,
		RewindTo:  targetRecordID,
		CreatedAt: time.Now(),
	}
	if err := s.appendUnlocked(sessionID, rec); err != nil {
		return err
	}
	doc := s.loadIndexUnlocked()
	doc.Sessions[sessionID] = s.rebuildSummaryUnlocked(sessionID)
	s.saveIndexUnlocked(doc)
	return nil
}

// Fork creates a brand-new independent linear session branched from sourceSessionID
// at atRecordID (or the latest effective record when atRecordID is empty).
// Implements runtime.SessionForker.
func (s *JSONLStore) Fork(_ context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	srcRecs, err := s.loadUnlocked(sourceSessionID, false)
	if err != nil {
		return "", err
	}
	if len(srcRecs) == 0 {
		return "", fmt.Errorf("session %q not found", sourceSessionID)
	}
	eff := runtime.EffectiveRecords(srcRecs)

	cut := len(eff)
	actualAt := ""
	if strings.TrimSpace(atRecordID) != "" {
		idx, rerr := runtime.ResolveRecordID(eff, atRecordID)
		if rerr != nil {
			return "", fmt.Errorf("session %q: %w", sourceSessionID, rerr)
		}
		cut = idx + 1
		actualAt = eff[idx].ID
	} else if len(eff) > 0 {
		actualAt = eff[len(eff)-1].ID
	}
	slice := eff[:cut]

	if strings.TrimSpace(newSessionID) == "" {
		newSessionID = uuid.NewString()
	}
	if _, err := os.Stat(s.path(newSessionID)); err == nil {
		return "", fmt.Errorf("target session %q already exists", newSessionID)
	}

	var srcCwd, srcModel, srcTitle string
	for _, r := range slice {
		if r.Kind == runtime.RecordMeta && r.Meta != nil {
			if v, _ := r.Meta["cwd"].(string); v != "" {
				srcCwd = v
			}
			if v, _ := r.Meta["model"].(string); v != "" {
				srcModel = v
			}
			if v, _ := r.Meta["title"].(string); v != "" {
				srcTitle = v
			}
		}
	}

	headerMeta := map[string]any{
		"sessionId": newSessionID,
		"cwd":       srcCwd,
		"model":     srcModel,
	}
	if srcTitle != "" {
		headerMeta["title"] = srcTitle + " (fork)"
	}

	var seq int64 = 1
	header := runtime.Record{
		ID:         uuid.NewString(),
		Seq:        seq,
		Kind:       runtime.RecordMeta,
		ForkedFrom: &runtime.ForkOrigin{SessionID: sourceSessionID, RecordID: actualAt},
		CreatedAt:  time.Now(),
		Meta:       headerMeta,
	}
	if err := s.appendUnlocked(newSessionID, header); err != nil {
		return "", err
	}
	for _, r := range slice {
		if r.Kind == runtime.RecordMeta || r.Kind == runtime.RecordSuspend || r.Kind == runtime.RecordResume {
			continue
		}
		seq++
		cp := r
		cp.Seq = seq
		if err := s.appendUnlocked(newSessionID, cp); err != nil {
			return "", err
		}
	}
	doc := s.loadIndexUnlocked()
	doc.Sessions[newSessionID] = s.rebuildSummaryUnlocked(newSessionID)
	s.saveIndexUnlocked(doc)
	return newSessionID, nil
}

// ResolveID resolves an exact session ID or a unique prefix against persisted sessions.
func (s *JSONLStore) ResolveID(prefix string) (string, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "", errors.New("session id is required")
	}
	s.mu.Lock()
	if _, err := os.Stat(s.path(prefix)); err == nil {
		s.mu.Unlock()
		return prefix, nil
	}
	s.mu.Unlock()

	list, err := s.ListSessions()
	if err != nil {
		return "", err
	}
	var matches []string
	for _, item := range list {
		if strings.HasPrefix(item.ID, prefix) {
			matches = append(matches, item.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q", ErrSessionNotFound, prefix)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("%w: %q (%d matches)", ErrAmbiguousSessionID, prefix, len(matches))
	}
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
	if err := os.Rename(tmpName, p); err != nil {
		return 0, err
	}
	doc := s.loadIndexUnlocked()
	doc.Sessions[sessionID] = s.rebuildSummaryUnlocked(sessionID)
	s.saveIndexUnlocked(doc)
	return dropped, nil
}

type SessionSummary struct {
	ID         string              `json:"id"`
	Title      string              `json:"title,omitempty"`
	Cwd        string              `json:"cwd,omitempty"`
	Model      string              `json:"model,omitempty"`
	ForkedFrom *runtime.ForkOrigin `json:"forkedFrom,omitempty"`
	TurnCount  int                 `json:"turnCount,omitempty"`
	UpdatedAt  time.Time           `json:"updatedAt"`
	Bytes      int64               `json:"bytes"`
	Preview    string              `json:"preview,omitempty"`
}

// DisplayTitle returns the user-assigned Title when present, falling back to the first user message preview.
func (sum SessionSummary) DisplayTitle() string {
	if strings.TrimSpace(sum.Title) != "" {
		return sum.Title
	}
	if strings.TrimSpace(sum.Preview) != "" {
		return sum.Preview
	}
	return "(empty)"
}

func (s *JSONLStore) Delete(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("session id is required")
	}
	if err := os.Remove(s.path(sessionID)); err != nil {
		return err
	}
	doc := s.loadIndexUnlocked()
	if _, ok := doc.Sessions[sessionID]; ok {
		delete(doc.Sessions, sessionID)
		s.saveIndexUnlocked(doc)
	}
	return nil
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
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	doc := s.loadIndexUnlocked()
	dirty := false
	present := make(map[string]struct{}, len(entries))
	out := make([]SessionSummary, 0, len(entries))

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		present[id] = struct{}{}

		cached, ok := doc.Sessions[id]
		if !ok || cached.Bytes != info.Size() || !cached.UpdatedAt.Equal(info.ModTime()) {
			cached = s.rebuildSummaryUnlocked(id)
			doc.Sessions[id] = cached
			dirty = true
		}
		out = append(out, cached)
	}
	for id := range doc.Sessions {
		if _, ok := present[id]; !ok {
			delete(doc.Sessions, id)
			dirty = true
		}
	}
	if dirty {
		s.saveIndexUnlocked(doc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

var (
	_ runtime.SessionStore  = (*JSONLStore)(nil)
	_ runtime.BlobReader    = (*JSONLStore)(nil)
	_ runtime.SessionForker = (*JSONLStore)(nil)
)
