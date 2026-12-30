package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
)

const (
	indexFileName = "index.json"
	indexLockName = ".index.lock"
)

type sessionIndexDoc struct {
	Version  int                    `json:"version"`
	Sessions map[string]SessionInfo `json:"sessions"`
}

func (s *JSONLStore) indexPath() string {
	return filepath.Join(s.dir, indexFileName)
}

func (s *JSONLStore) withIndexLockUnlocked(fn func()) {
	f, err := os.OpenFile(filepath.Join(s.dir, indexLockName), os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		if lockFile(f) == nil {
			defer unlockFile(f)
		}
		defer f.Close()
	}
	fn()
}

func (s *JSONLStore) loadIndexUnlocked() sessionIndexDoc {
	doc := sessionIndexDoc{Version: 1, Sessions: map[string]SessionInfo{}}
	b, err := os.ReadFile(s.indexPath())
	if err != nil || len(b) == 0 {
		return doc
	}
	if err := json.Unmarshal(b, &doc); err != nil || doc.Sessions == nil {
		return sessionIndexDoc{Version: 1, Sessions: map[string]SessionInfo{}}
	}
	return doc
}

func (s *JSONLStore) saveIndexUnlocked(doc sessionIndexDoc) {
	doc.Version = 1
	if doc.Sessions == nil {
		doc.Sessions = map[string]SessionInfo{}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(s.dir, ".index-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, s.indexPath()); err != nil {
		_ = os.Remove(tmpName)
	}
}

func (s *JSONLStore) updateIndexForRecordUnlocked(sessionID string, rec runtime.Record) {
	s.withIndexLockUnlocked(func() {
		doc := s.loadIndexUnlocked()
		sum, exists := doc.Sessions[sessionID]
		if !exists {
			sum = SessionInfo{ID: sessionID}
		}
		applyRecordToSummary(&sum, rec)
		if p, err := s.path(sessionID); err == nil {
			if info, err := os.Stat(p); err == nil {
				sum.UpdatedAt = info.ModTime()
				sum.Bytes = info.Size()
			} else {
				sum.UpdatedAt = time.Now()
			}
		} else {
			sum.UpdatedAt = time.Now()
		}
		doc.Sessions[sessionID] = sum
		s.saveIndexUnlocked(doc)
	})
}

func (s *JSONLStore) rebuildSummaryUnlocked(sessionID string) SessionInfo {
	sum := SessionInfo{ID: sessionID}
	p, err := s.path(sessionID)
	if err != nil {
		return sum
	}
	if info, err := os.Stat(p); err == nil {
		sum.UpdatedAt = info.ModTime()
		sum.Bytes = info.Size()
	}

	seenIDs := make(map[string]struct{})
	scanFile := func(filePath string) {
		f, ferr := os.Open(filePath)
		if ferr != nil {
			return
		}
		defer f.Close()
		r := bufio.NewReaderSize(f, 32*1024)
		for {
			lineBytes, rerr := r.ReadBytes('\n')
			if len(lineBytes) > 0 {
				var rec runtime.Record
				if json.Unmarshal(bytes.TrimSpace(lineBytes), &rec) == nil {
					if rec.ID != "" {
						if _, dup := seenIDs[rec.ID]; dup {
							continue
						}
						seenIDs[rec.ID] = struct{}{}
					}
					applyRecordToSummary(&sum, rec)
				}
			}
			if rerr != nil {
				break
			}
		}
	}

	if files, serr := s.listArchiveFilesUnlocked(sessionID); serr == nil {
		sum.ArchiveCount = len(files)
		for _, af := range files {
			scanFile(af.path)
		}
	}
	scanFile(p)
	return sum
}

func applyRecordToSummary(sum *SessionInfo, rec runtime.Record) {
	if rec.ForkedFrom != nil && sum.ForkedFrom == nil {
		cp := *rec.ForkedFrom
		sum.ForkedFrom = &cp
	}
	switch rec.Kind {
	case runtime.RecordMeta:
		if rec.Meta != nil {
			if cwd := strings.TrimSpace(metaString(rec.Meta, MetaKeyCwd)); cwd != "" {
				sum.Cwd = cwd
			}
			if model := strings.TrimSpace(metaString(rec.Meta, MetaKeyModel)); model != "" {
				sum.Model = model
			}
			if title := strings.TrimSpace(metaString(rec.Meta, MetaKeyTitle)); title != "" {
				sum.Title = title
			}
		}
	case runtime.RecordMessage:
		if rec.Message != nil && rec.Message.Role == runtime.RoleUser {
			sum.TurnCount++
			if sum.Preview == "" {
				sum.Preview = formatPreview(rec.Message.Text())
			}
		}
	}
}

func formatPreview(text string) string {
	flat := strings.Join(strings.Fields(text), " ")
	runes := []rune(flat)
	if len(runes) > 64 {
		return string(runes[:64]) + "…"
	}
	return flat
}
