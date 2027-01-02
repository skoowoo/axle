// Package store persists session timelines as JSONL logs, archives, and blobs.
package store

import (
	"bufio"
	"bytes"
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
	"github.com/skoowoo/axle/runtime"
)

var (
	ErrSessionNotFound    = errors.New("session not found")
	ErrAmbiguousSessionID = errors.New("ambiguous session prefix")
	ErrInvalidSessionID   = errors.New("invalid session id")
)

// JSONLStore persists each session as an active JSONL log (<session-id>.jsonl)
// with compact-triggered rotation into archive/<session-id>/<NNNNNN>.jsonl,
// externalized content-addressed blobs (blobs/<sha256>), stable per-session
// lockfiles (.locks/<session-id>.lock), and a self-healing metadata index (index.json).
type JSONLStore struct {
	dir       string
	rotation  RotationConfig
	retention ArchiveRetention
	mu        sync.Mutex
	compacted map[string]bool
}

var _ runtime.SessionStore = (*JSONLStore)(nil)

func NewJSONLStore(dir string, opts ...JSONLStoreOption) (*JSONLStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &JSONLStore{
		dir:       dir,
		rotation:  defaultRotationConfig(),
		compacted: map[string]bool{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

type SessionInfo struct {
	ID           string              `json:"id"`
	Title        string              `json:"title,omitempty"`
	Cwd          string              `json:"cwd,omitempty"`
	Model        string              `json:"model,omitempty"`
	ForkedFrom   *runtime.ForkOrigin `json:"forkedFrom,omitempty"`
	TurnCount    int                 `json:"turnCount,omitempty"`
	ArchiveCount int                 `json:"archiveCount,omitempty"`
	UpdatedAt    time.Time           `json:"updatedAt"`
	Bytes        int64               `json:"bytes"`
	Preview      string              `json:"preview,omitempty"`
}

// DisplayTitle returns the user-assigned Title when present, falling back to the first user message preview.
func (sum SessionInfo) DisplayTitle() string {
	if strings.TrimSpace(sum.Title) != "" {
		return sum.Title
	}
	if strings.TrimSpace(sum.Preview) != "" {
		return sum.Preview
	}
	return "(empty)"
}

// --- SessionStore & Optional Session Ports ---

func (s *JSONLStore) OpenOrCreate(_ context.Context, sessionID string, meta runtime.SessionMeta) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	id, err := validateSessionID(sessionID)
	if err != nil {
		return "", err
	}
	sessionID = id
	p, err := s.path(sessionID)
	if err != nil {
		return "", err
	}
	var createdHeader *runtime.Record
	err = s.withSessionLockUnlocked(sessionID, func() error {
		if _, serr := os.Stat(p); serr == nil {
			return nil
		} else if !errors.Is(serr, os.ErrNotExist) {
			return serr
		}

		headerMeta := make(map[string]any, len(meta.Meta)+3)
		for k, v := range meta.Meta {
			headerMeta[k] = v
		}
		headerMeta[MetaKeySessionID] = sessionID
		headerMeta[MetaKeyCwd] = meta.Cwd
		headerMeta[MetaKeyModel] = meta.Model

		header := runtime.Record{
			ID:        uuid.NewString(),
			Seq:       1,
			Kind:      runtime.RecordMeta,
			CreatedAt: time.Now(),
			Meta:      headerMeta,
		}
		if aerr := s.appendUnlocked(sessionID, header); aerr != nil {
			return aerr
		}
		createdHeader = &header
		return nil
	})
	if err != nil {
		return "", err
	}
	if createdHeader != nil {
		s.updateIndexForRecordUnlocked(sessionID, *createdHeader)
	}
	return sessionID, nil
}

func (s *JSONLStore) Append(_ context.Context, sessionID string, rec runtime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := validateSessionID(sessionID)
	if err != nil {
		return err
	}
	sessionID = id
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = uuid.NewString()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now()
	}

	var ext runtime.Record
	rotated := false
	err = s.withStoreLockUnlocked(false, func() error {
		return s.withSessionLockUnlocked(sessionID, func() error {
			var eerr error
			ext, eerr = s.externalizeRecord(rec)
			if eerr != nil {
				return eerr
			}
			if ext.Seq <= 0 {
				ext.Seq = s.nextSeqUnlocked(sessionID)
			}
			if aerr := s.appendUnlocked(sessionID, ext); aerr != nil {
				return aerr
			}
			if ext.Kind == runtime.RecordCompact && strings.TrimSpace(ext.Summary) != "" {
				s.setCompactedUnlocked(sessionID, true)
				// Rotation is best-effort maintenance after the compact record is
				// already durably appended; returning a rotation error would mislead
				// callers into retrying and duplicating the record.
				if ok, rerr := s.rotateIfNeededUnlocked(sessionID); rerr == nil && ok {
					rotated = true
					if s.retention.enabled() {
						_, _ = s.pruneSessionArchivesUnlocked(sessionID, time.Now())
					}
				}
			}
			return nil
		})
	})
	if err != nil {
		return err
	}

	if rotated {
		s.withIndexLockUnlocked(func() {
			doc := s.loadIndexUnlocked()
			doc.Sessions[sessionID] = s.rebuildSummaryUnlocked(sessionID)
			s.saveIndexUnlocked(doc)
		})
	} else {
		s.updateIndexForRecordUnlocked(sessionID, ext)
	}
	return nil
}

func (s *JSONLStore) Load(_ context.Context, sessionID string) ([]runtime.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := validateSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	sessionID = id
	var recs []runtime.Record
	err = s.withSessionLockUnlocked(sessionID, func() error {
		var lerr error
		recs, lerr = s.loadUnlocked(sessionID, true)
		if lerr != nil {
			return lerr
		}
		s.setCompactedUnlocked(sessionID, hasCompactedRecords(recs) || s.hasArchivesUnlocked(sessionID))
		return nil
	})
	return recs, err
}

// HasCompactedHistory reports whether sessionID has a non-empty compaction checkpoint
// or rotated archive files, using the in-memory cache populated by Load and Append
// to avoid per-step disk reads.
func (s *JSONLStore) HasCompactedHistory(_ context.Context, sessionID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := validateSessionID(sessionID)
	if err != nil {
		return false, err
	}
	sessionID = id
	if v, ok := s.compacted[sessionID]; ok {
		return v, nil
	}
	var has bool
	err = s.withSessionLockUnlocked(sessionID, func() error {
		recs, lerr := s.loadUnlocked(sessionID, false)
		if lerr != nil {
			return lerr
		}
		has = hasCompactedRecords(recs) || s.hasArchivesUnlocked(sessionID)
		s.setCompactedUnlocked(sessionID, has)
		return nil
	})
	return has, err
}

// Fork creates a brand-new independent linear session branched from sourceSessionID
// at atRecordID (or the latest record when atRecordID is empty).
// Implements session.Forker.
func (s *JSONLStore) Fork(_ context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	srcID, err := validateSessionID(sourceSessionID)
	if err != nil {
		return "", err
	}
	sourceSessionID = srcID

	var (
		slice    []runtime.Record
		actualAt string
	)
	newSessionID = strings.TrimSpace(newSessionID)
	if newSessionID == "" {
		newSessionID = uuid.NewString()
	}
	newID, err := validateSessionID(newSessionID)
	if err != nil {
		return "", err
	}
	newSessionID = newID
	newPath, err := s.path(newSessionID)
	if err != nil {
		return "", err
	}

	err = s.withStoreLockUnlocked(false, func() error {
		if serr := s.withSessionLockUnlocked(sourceSessionID, func() error {
			srcRecs, lerr := s.loadHistoryUnlocked(sourceSessionID, false)
			if lerr != nil {
				return lerr
			}
			if len(srcRecs) == 0 {
				return fmt.Errorf("session %q not found", sourceSessionID)
			}
			cut := len(srcRecs)
			if strings.TrimSpace(atRecordID) != "" {
				idx, rerr := ResolveRecordID(srcRecs, atRecordID)
				if rerr != nil {
					return fmt.Errorf("session %q: %w", sourceSessionID, rerr)
				}
				cut = idx + 1
				actualAt = srcRecs[idx].ID
			} else {
				actualAt = srcRecs[len(srcRecs)-1].ID
			}
			slice = srcRecs[:cut]
			return nil
		}); serr != nil {
			return serr
		}

		var srcCwd, srcModel, srcTitle string
		for _, r := range slice {
			if r.Kind == runtime.RecordMeta && r.Meta != nil {
				if v := metaString(r.Meta, MetaKeyCwd); v != "" {
					srcCwd = v
				}
				if v := metaString(r.Meta, MetaKeyModel); v != "" {
					srcModel = v
				}
				if v := metaString(r.Meta, MetaKeyTitle); v != "" {
					srcTitle = v
				}
			}
		}

		headerMeta := map[string]any{
			MetaKeySessionID: newSessionID,
			MetaKeyCwd:       srcCwd,
			MetaKeyModel:     srcModel,
		}
		if srcTitle != "" {
			headerMeta[MetaKeyTitle] = srcTitle + " (fork)"
		}

		var seq int64 = 1
		outRecs := make([]runtime.Record, 0, len(slice)+1)
		outRecs = append(outRecs, runtime.Record{
			ID:         uuid.NewString(),
			Seq:        seq,
			Kind:       runtime.RecordMeta,
			ForkedFrom: &runtime.ForkOrigin{SessionID: sourceSessionID, RecordID: actualAt},
			CreatedAt:  time.Now(),
			Meta:       headerMeta,
		})
		for _, r := range slice {
			if r.Kind == runtime.RecordMeta || r.Kind == runtime.RecordSuspend || r.Kind == runtime.RecordResume {
				continue
			}
			seq++
			cp := r
			cp.Seq = seq
			outRecs = append(outRecs, cp)
		}

		return s.withSessionLockUnlocked(newSessionID, func() error {
			if _, serr := os.Stat(newPath); serr == nil {
				return fmt.Errorf("target session %q already exists", newSessionID)
			}
			return writeRecordsAtomic(s.dir, ".fork-*", newPath, outRecs)
		})
	})
	if err != nil {
		return "", err
	}
	s.withIndexLockUnlocked(func() {
		doc := s.loadIndexUnlocked()
		doc.Sessions[newSessionID] = s.rebuildSummaryUnlocked(newSessionID)
		s.saveIndexUnlocked(doc)
	})
	return newSessionID, nil
}

// --- Catalog & Maintenance ---

func (s *JSONLStore) List() ([]SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	out := make([]SessionInfo, 0, len(entries))
	s.withIndexLockUnlocked(func() {
		doc := s.loadIndexUnlocked()
		dirty := false
		present := make(map[string]struct{}, len(entries))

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
	})
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

func (s *JSONLStore) LatestID() (string, error) {
	list, err := s.List()
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "", nil
	}
	return list[0].ID, nil
}

// ResolveID resolves an exact session ID or a unique prefix against persisted sessions.
func (s *JSONLStore) ResolveID(prefix string) (string, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "", errors.New("session id is required")
	}
	if p, err := s.path(prefix); err == nil {
		s.mu.Lock()
		_, statErr := os.Stat(p)
		s.mu.Unlock()
		if statErr == nil {
			return prefix, nil
		}
	}

	list, err := s.List()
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

// Rename sets a human-friendly title on a session (appending a RecordMeta entry and updating index.json).
func (s *JSONLStore) Rename(_ context.Context, sessionID, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return errors.New("session title is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := validateSessionID(sessionID)
	if err != nil {
		return err
	}
	sessionID = id
	p, err := s.path(sessionID)
	if err != nil {
		return err
	}
	var rec runtime.Record
	err = s.withSessionLockUnlocked(sessionID, func() error {
		if _, serr := os.Stat(p); serr != nil {
			return fmt.Errorf("session %q not found", sessionID)
		}
		rec = runtime.Record{
			ID:        uuid.NewString(),
			Seq:       s.nextSeqUnlocked(sessionID),
			Kind:      runtime.RecordMeta,
			CreatedAt: time.Now(),
			Meta:      map[string]any{MetaKeyTitle: title},
		}
		return s.appendUnlocked(sessionID, rec)
	})
	if err != nil {
		return err
	}
	s.updateIndexForRecordUnlocked(sessionID, rec)
	return nil
}

func (s *JSONLStore) Delete(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := validateSessionID(sessionID)
	if err != nil {
		return err
	}
	sessionID = id
	p, err := s.path(sessionID)
	if err != nil {
		return err
	}
	err = s.withSessionLockUnlocked(sessionID, func() error {
		if rerr := os.Remove(p); rerr != nil {
			return rerr
		}
		if archDir, aerr := s.sessionArchiveDir(sessionID); aerr == nil {
			_ = os.RemoveAll(archDir)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Keep .locks/<session-id>.lock in place so concurrent processes holding or
	// acquiring flock on this session ID never split across distinct inodes.
	delete(s.compacted, sessionID)
	s.withIndexLockUnlocked(func() {
		doc := s.loadIndexUnlocked()
		if _, ok := doc.Sessions[sessionID]; ok {
			delete(doc.Sessions, sessionID)
			s.saveIndexUnlocked(doc)
		}
	})
	return nil
}

// Repair drops any unparseable lines (e.g. a truncated trailing line after a crash)
// and rewrites the session file atomically, returning how many lines were removed.
func (s *JSONLStore) Repair(sessionID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id, err := validateSessionID(sessionID)
	if err != nil {
		return 0, err
	}
	sessionID = id
	p, err := s.path(sessionID)
	if err != nil {
		return 0, err
	}
	dropped := 0
	err = s.withSessionLockUnlocked(sessionID, func() error {
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		var kept [][]byte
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
			return nil
		}
		var out bytes.Buffer
		for _, line := range kept {
			out.Write(line)
			out.WriteByte('\n')
		}
		tmp, cerr := os.CreateTemp(s.dir, ".axle-repair-*")
		if cerr != nil {
			return cerr
		}
		tmpName := tmp.Name()
		defer func() { _ = os.Remove(tmpName) }()
		if _, werr := tmp.Write(out.Bytes()); werr != nil {
			_ = tmp.Close()
			return werr
		}
		if werr := tmp.Chmod(0o600); werr != nil {
			_ = tmp.Close()
			return werr
		}
		if werr := tmp.Sync(); werr != nil {
			_ = tmp.Close()
			return werr
		}
		if werr := tmp.Close(); werr != nil {
			return werr
		}
		return os.Rename(tmpName, p)
	})
	if err != nil || dropped == 0 {
		return dropped, err
	}
	delete(s.compacted, sessionID)
	s.withIndexLockUnlocked(func() {
		doc := s.loadIndexUnlocked()
		doc.Sessions[sessionID] = s.rebuildSummaryUnlocked(sessionID)
		s.saveIndexUnlocked(doc)
	})
	return dropped, nil
}

// --- Internal Helpers ---

func validateSessionID(sessionID string) (string, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return "", fmt.Errorf("%w: %q", ErrInvalidSessionID, sessionID)
	}
	return id, nil
}

func (s *JSONLStore) path(sessionID string) (string, error) {
	id, err := validateSessionID(sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.dir, id+".jsonl"), nil
}

func (s *JSONLStore) setCompactedUnlocked(sessionID string, has bool) {
	if s.compacted == nil {
		s.compacted = map[string]bool{}
	}
	s.compacted[sessionID] = has
}

func (s *JSONLStore) nextSeqUnlocked(sessionID string) int64 {
	p, err := s.path(sessionID)
	if err != nil {
		return 1
	}
	f, err := os.Open(p)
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
	p, err := s.path(sessionID)
	if err != nil {
		return err
	}
	if err := truncateIncompleteTail(p, true); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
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

func (s *JSONLStore) loadUnlocked(sessionID string, hydrate bool) ([]runtime.Record, error) {
	p, err := s.path(sessionID)
	if err != nil {
		return nil, err
	}
	_ = truncateIncompleteTail(p, false)
	out, err := readRecordsFile(p, sessionID)
	if err != nil {
		return nil, err
	}
	if hydrate {
		s.hydrateActiveWindow(out)
	}
	return out, nil
}
