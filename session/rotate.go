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
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

const (
	// DefaultKeepCheckpoints keeps the most recent compaction checkpoint inside
	// the active <session-id>.jsonl file during continuous work so recently
	// compacted turns remain available for in-memory lexical cues while older
	// completed history rotates into archive/<session-id>/.
	DefaultKeepCheckpoints = 1

	// DefaultRotateIdleGap is the minimum inactivity duration required together
	// with crossing a calendar day (strict AND) to rotate all compacted-away
	// records before the latest KeepFrom into archive/<session-id>/.
	DefaultRotateIdleGap = 12 * time.Hour

	// DefaultRotateMaxActiveBytes is the hard size safety backstop (4 MiB) for
	// the active <session-id>.jsonl file on compaction.
	DefaultRotateMaxActiveBytes int64 = 4 << 20
)

// RotationConfig controls when JSONLStore rotates compacted history out of the
// active <session-id>.jsonl file into immutable archive/<session-id>/<NNNNNN>.jsonl files.
//
// Rotation runs only when a RecordCompact with a valid KeepFrom boundary is
// appended and no unresolved suspension checkpoint is active:
//
//  1. New-day idle boundary (strict AND): when activity crossed a calendar day
//     AND was idle for at least RotateIdleGap (default 12h), records before the
//     latest KeepFrom rotate into an archive file.
//  2. Continuous-work lag: during active work, the active file keeps up to
//     KeepCheckpoints (default 1) checkpoints; once exceeded, older completed
//     history through the evicted checkpoint rotates into an archive file.
//  3. Size backstop: when the active file reaches MaxActiveBytes (default 4 MiB),
//     records before the latest KeepFrom rotate into an archive file.
type RotationConfig struct {
	// KeepCheckpoints sets how many recent compaction checkpoints stay in the
	// active file during continuous work. Zero uses DefaultKeepCheckpoints (1);
	// negative disables checkpoint-count rotation.
	KeepCheckpoints int
	// RotateIdleGap, combined with crossing a calendar day (strict AND), triggers
	// rotation up to the latest KeepFrom. Zero uses DefaultRotateIdleGap (12h);
	// negative disables day+idle rotation.
	RotateIdleGap time.Duration
	// MaxActiveBytes is the hard size safety backstop for the active file.
	// Zero uses DefaultRotateMaxActiveBytes (4 MiB); negative disables size rotation.
	MaxActiveBytes int64
}

// ArchiveRetention controls how long rotated archive files under
// archive/<session-id>/ are kept. Zero values keep all archives indefinitely.
type ArchiveRetention struct {
	// MaxFiles caps the number of retained archive files per session; oldest
	// files beyond this limit are deleted after rotation and by PruneArchives.
	MaxFiles int
	// MaxAge removes archive files whose modification time is older than this
	// duration after rotation and during PruneArchives.
	MaxAge time.Duration
}

// JSONLStoreOption customizes JSONLStore behavior.
type JSONLStoreOption func(*JSONLStore)

// WithRotation configures automatic compact-triggered rotation in JSONLStore.
func WithRotation(cfg RotationConfig) JSONLStoreOption {
	return func(s *JSONLStore) {
		s.rotation = normalizeRotationConfig(cfg)
	}
}

// WithoutRotation disables automatic rotation, keeping each session in a single active JSONL file.
func WithoutRotation() JSONLStoreOption {
	return func(s *JSONLStore) {
		s.rotation = RotationConfig{
			KeepCheckpoints: -1,
			RotateIdleGap:   -1,
			MaxActiveBytes:  -1,
		}
	}
}

// WithArchiveRetention configures automatic and explicit pruning of rotated archive files.
func WithArchiveRetention(cfg ArchiveRetention) JSONLStoreOption {
	return func(s *JSONLStore) {
		s.retention = normalizeArchiveRetention(cfg)
	}
}

func defaultRotationConfig() RotationConfig {
	return RotationConfig{
		KeepCheckpoints: DefaultKeepCheckpoints,
		RotateIdleGap:   DefaultRotateIdleGap,
		MaxActiveBytes:  DefaultRotateMaxActiveBytes,
	}
}

func normalizeRotationConfig(cfg RotationConfig) RotationConfig {
	if cfg.KeepCheckpoints == 0 {
		cfg.KeepCheckpoints = DefaultKeepCheckpoints
	} else if cfg.KeepCheckpoints < 0 {
		cfg.KeepCheckpoints = -1
	}
	if cfg.RotateIdleGap == 0 {
		cfg.RotateIdleGap = DefaultRotateIdleGap
	} else if cfg.RotateIdleGap < 0 {
		cfg.RotateIdleGap = -1
	}
	if cfg.MaxActiveBytes == 0 {
		cfg.MaxActiveBytes = DefaultRotateMaxActiveBytes
	} else if cfg.MaxActiveBytes < 0 {
		cfg.MaxActiveBytes = -1
	}
	return cfg
}

func normalizeArchiveRetention(cfg ArchiveRetention) ArchiveRetention {
	if cfg.MaxFiles < 0 {
		cfg.MaxFiles = 0
	}
	if cfg.MaxAge < 0 {
		cfg.MaxAge = 0
	}
	return cfg
}

func (r ArchiveRetention) enabled() bool {
	return r.MaxFiles > 0 || r.MaxAge > 0
}

// ArchivePruneReport summarizes one archive retention pruning pass across sessions.
type ArchivePruneReport struct {
	RemovedFiles   int
	ReclaimedBytes int64
}

type archiveFile struct {
	num     int
	name    string
	path    string
	size    int64
	modTime time.Time
}

func (s *JSONLStore) locksDir() string {
	return filepath.Join(s.dir, ".locks")
}

// withSessionLockUnlocked acquires a cross-process advisory lock on a dedicated
// stable lockfile (.locks/<session-id>.lock) that is never renamed or replaced,
// preventing Unix flock inode drift across atomic os.Rename rotations and repairs.
// Never nest withSessionLockUnlocked with withIndexLockUnlocked.
func (s *JSONLStore) withSessionLockUnlocked(sessionID string, fn func() error) error {
	id, err := validateSessionID(sessionID)
	if err != nil {
		return err
	}
	dir := s.locksDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lockPath := filepath.Join(dir, id+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return err
	}
	defer unlockFile(f)
	return fn()
}

func (s *JSONLStore) archiveRootDir() string {
	return filepath.Join(s.dir, "archive")
}

func (s *JSONLStore) sessionArchiveDir(sessionID string) (string, error) {
	id, err := validateSessionID(sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.archiveRootDir(), id), nil
}

func parseArchiveNum(name string) (int, bool) {
	if !strings.HasSuffix(name, ".jsonl") {
		return 0, false
	}
	stem := strings.TrimSuffix(name, ".jsonl")
	if stem == "" {
		return 0, false
	}
	for i := 0; i < len(stem); i++ {
		if stem[i] < '0' || stem[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(stem)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (s *JSONLStore) listArchiveFilesUnlocked(sessionID string) ([]archiveFile, error) {
	dir, err := s.sessionArchiveDir(sessionID)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var files []archiveFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		num, ok := parseArchiveNum(e.Name())
		if !ok {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		files = append(files, archiveFile{
			num:     num,
			name:    e.Name(),
			path:    filepath.Join(dir, e.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].num < files[j].num })
	return files, nil
}

func (s *JSONLStore) hasArchivesUnlocked(sessionID string) bool {
	files, err := s.listArchiveFilesUnlocked(sessionID)
	return err == nil && len(files) > 0
}

func readRecordsFile(path, label string) ([]runtime.Record, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var out []runtime.Record
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		lineBytes, err := r.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := bytes.TrimSpace(lineBytes)
			if len(line) > 0 {
				var rec runtime.Record
				if uerr := json.Unmarshal(line, &rec); uerr != nil {
					return nil, fmt.Errorf("corrupt session %s: %w", label, uerr)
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
	return out, nil
}

// LoadHistory returns the session's complete chronological record timeline across
// all retained archive files and the active file. Externalized blobs are hydrated
// only within the active post-compaction window (never on archived history).
// Implements runtime.SessionHistoryReader.
func (s *JSONLStore) LoadHistory(_ context.Context, sessionID string) ([]runtime.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var full []runtime.Record
	err := s.withSessionLockUnlocked(sessionID, func() error {
		var lerr error
		full, lerr = s.loadHistoryUnlocked(sessionID, true)
		return lerr
	})
	return full, err
}

func (s *JSONLStore) loadHistoryUnlocked(sessionID string, hydrateActive bool) ([]runtime.Record, error) {
	active, err := s.loadUnlocked(sessionID, hydrateActive)
	if err != nil {
		return nil, err
	}
	if len(active) == 0 {
		return nil, nil
	}
	files, err := s.listArchiveFilesUnlocked(sessionID)
	if err != nil || len(files) == 0 {
		return active, err
	}

	var full []runtime.Record
	seenIDs := make(map[string]struct{}, len(active))
	appendUnique := func(rec runtime.Record) {
		if rec.ID != "" {
			if _, dup := seenIDs[rec.ID]; dup {
				return
			}
			seenIDs[rec.ID] = struct{}{}
		}
		full = append(full, rec)
	}

	activeStart := 0
	if active[0].Kind == runtime.RecordMeta {
		appendUnique(active[0])
		activeStart = 1
	}
	for _, af := range files {
		recs, rerr := readRecordsFile(af.path, sessionID+"/"+af.name)
		if rerr != nil {
			return nil, rerr
		}
		for _, rec := range recs {
			appendUnique(rec)
		}
	}
	for _, rec := range active[activeStart:] {
		appendUnique(rec)
	}
	return full, nil
}

func formatPreview(text string) string {
	flat := strings.Join(strings.Fields(text), " ")
	runes := []rune(flat)
	if len(runes) > 64 {
		return string(runes[:64]) + "…"
	}
	return flat
}

func latestActivityTimeBefore(records []runtime.Record, limit int) time.Time {
	for i := limit - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind != runtime.RecordMessage && r.Kind != runtime.RecordCompact {
			continue
		}
		if !r.CreatedAt.IsZero() {
			return r.CreatedAt
		}
	}
	return time.Time{}
}

// isNewDayIdleBreak reports whether older -> newer BOTH crossed a calendar day
// (evaluated in newer's timezone) AND spanned at least minGap of inactivity.
func isNewDayIdleBreak(older, newer time.Time, minGap time.Duration) bool {
	if minGap <= 0 || older.IsZero() || newer.IsZero() {
		return false
	}
	if newer.Sub(older) < minGap {
		return false
	}
	y1, m1, d1 := older.In(newer.Location()).Date()
	y2, m2, d2 := newer.Date()
	return y1 != y2 || m1 != m2 || d1 != d2
}

// selectRotationCut determines whether records should rotate under cfg and, if so,
// returns the exclusive index cutIdx (all non-meta records at i < cutIdx move into
// the new archive file, preserving strict chronological and Seq order).
func selectRotationCut(records []runtime.Record, fileSize int64, cfg RotationConfig) (cutIdx int, ok bool) {
	var compactIndices []int
	for i, r := range records {
		if r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != "" {
			compactIndices = append(compactIndices, i)
		}
	}
	if len(compactIndices) == 0 {
		return 0, false
	}
	lastCompact := compactIndices[len(compactIndices)-1]
	keep := records[lastCompact].KeepFrom
	if keep == "" {
		return 0, false
	}
	latestKeepFromIdx := -1
	for i, r := range records {
		if r.ID == keep {
			latestKeepFromIdx = i
			break
		}
	}
	if latestKeepFromIdx <= 0 {
		return 0, false
	}

	// 1. Strict new-day idle boundary: crossed calendar day AND idle >= RotateIdleGap
	// (either immediately before the compaction itself or across the KeepFrom boundary).
	if cfg.RotateIdleGap > 0 {
		beforeCompact := latestActivityTimeBefore(records, lastCompact)
		beforeTail := latestActivityTimeBefore(records, latestKeepFromIdx)
		if isNewDayIdleBreak(beforeCompact, records[lastCompact].CreatedAt, cfg.RotateIdleGap) ||
			isNewDayIdleBreak(beforeTail, records[latestKeepFromIdx].CreatedAt, cfg.RotateIdleGap) {
			return latestKeepFromIdx, true
		}
	}

	// 2. Hard size safety backstop.
	if cfg.MaxActiveBytes > 0 && fileSize >= cfg.MaxActiveBytes {
		return latestKeepFromIdx, true
	}

	// 3. Continuous-work lag: keep up to KeepCheckpoints checkpoints in the active
	// file; once exceeded, archive completed older history through the evicted checkpoint.
	if cfg.KeepCheckpoints > 0 && len(compactIndices) > cfg.KeepCheckpoints {
		evictIdx := compactIndices[len(compactIndices)-1-cfg.KeepCheckpoints]
		if evictIdx < latestKeepFromIdx {
			return evictIdx + 1, true
		}
	}

	return 0, false
}

func splitForRotation(sessionID string, records []runtime.Record, cutIdx int) (header runtime.Record, archived, active []runtime.Record, ok bool) {
	if cutIdx <= 0 || cutIdx >= len(records) {
		return runtime.Record{}, nil, nil, false
	}

	headerMeta := map[string]any{"sessionId": sessionID}
	var (
		headerID      string
		headerCreated time.Time
		forkOrigin    *runtime.ForkOrigin
	)
	for _, r := range records {
		if r.ForkedFrom != nil && forkOrigin == nil {
			cp := *r.ForkedFrom
			forkOrigin = &cp
		}
		if r.Kind == runtime.RecordMeta {
			if headerID == "" {
				headerID = r.ID
				headerCreated = r.CreatedAt
			}
			for k, v := range r.Meta {
				headerMeta[k] = v
			}
		}
	}

	for i, r := range records {
		if r.Kind == runtime.RecordMeta {
			continue
		}
		if i < cutIdx {
			archived = append(archived, r)
		} else {
			active = append(active, r)
		}
	}
	if len(archived) == 0 || len(active) == 0 {
		return runtime.Record{}, nil, nil, false
	}

	if headerID == "" {
		headerID = uuid.NewString()
	}
	if headerCreated.IsZero() {
		headerCreated = time.Now()
	}
	headerMeta["sessionId"] = sessionID

	header = runtime.Record{
		ID:         headerID,
		Seq:        1,
		Kind:       runtime.RecordMeta,
		ForkedFrom: forkOrigin,
		CreatedAt:  headerCreated,
		Meta:       headerMeta,
	}
	return header, archived, active, true
}

func writeRecordsAtomic(dir, tempPattern, target string, records []runtime.Record) error {
	var buf bytes.Buffer
	for _, rec := range records {
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		cleanup()
		return err
	}
	return nil
}

func (s *JSONLStore) rotateIfNeededUnlocked(sessionID string) (bool, error) {
	if s.rotation.KeepCheckpoints < 0 && s.rotation.RotateIdleGap < 0 && s.rotation.MaxActiveBytes < 0 {
		return false, nil
	}
	p, err := s.path(sessionID)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(p)
	if err != nil {
		return false, err
	}
	if s.rotation.KeepCheckpoints < 0 && s.rotation.RotateIdleGap < 0 && info.Size() < s.rotation.MaxActiveBytes {
		return false, nil
	}

	recs, err := s.loadUnlocked(sessionID, false)
	if err != nil || len(recs) == 0 {
		return false, err
	}
	if runtime.HasActiveSuspension(recs) {
		return false, nil
	}
	cutIdx, shouldRotate := selectRotationCut(recs, info.Size(), s.rotation)
	if !shouldRotate {
		return false, nil
	}
	header, archived, active, ok := splitForRotation(sessionID, recs, cutIdx)
	if !ok {
		return false, nil
	}

	archDir, err := s.sessionArchiveDir(sessionID)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		return false, err
	}
	files, err := s.listArchiveFilesUnlocked(sessionID)
	if err != nil {
		return false, err
	}

	// Deduplicate against the latest existing archive file so retrying rotation
	// after a crash between archive write and active rename is idempotent.
	toArchive := archived
	if len(files) > 0 {
		last := files[len(files)-1]
		if prevRecs, perr := readRecordsFile(last.path, sessionID+"/"+last.name); perr == nil && len(prevRecs) > 0 {
			alreadyArchived := make(map[string]struct{}, len(prevRecs))
			for _, r := range prevRecs {
				if r.ID != "" {
					alreadyArchived[r.ID] = struct{}{}
				}
			}
			filtered := make([]runtime.Record, 0, len(archived))
			for _, r := range archived {
				if r.ID != "" {
					if _, exists := alreadyArchived[r.ID]; exists {
						continue
					}
				}
				filtered = append(filtered, r)
			}
			toArchive = filtered
		}
	}

	var writtenArchivePath string
	if len(toArchive) > 0 {
		nextNum := 1
		if len(files) > 0 {
			nextNum = files[len(files)-1].num + 1
		}
		archPath := filepath.Join(archDir, fmt.Sprintf("%06d.jsonl", nextNum))

		// Write the immutable archive file BEFORE replacing the active file so
		// no record or blob reference is ever lost if a crash occurs mid-rotation.
		if err := writeRecordsAtomic(archDir, ".archive-*", archPath, toArchive); err != nil {
			return false, err
		}
		writtenArchivePath = archPath
	}

	nextActive := make([]runtime.Record, 0, 1+len(active))
	nextActive = append(nextActive, header)
	nextActive = append(nextActive, active...)
	if err := writeRecordsAtomic(s.dir, ".rotate-*", p, nextActive); err != nil {
		if writtenArchivePath != "" {
			_ = os.Remove(writtenArchivePath)
		}
		return false, err
	}

	return true, nil
}

// PruneArchives enforces the configured ArchiveRetention policy across all
// sessions' archive files. Call GCBlobs afterwards to reclaim any blobs that
// were referenced only by removed archive files.
func (s *JSONLStore) PruneArchives() (ArchivePruneReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var report ArchivePruneReport
	if !s.retention.enabled() {
		return report, nil
	}

	var pruneErr error
	now := time.Now()
	s.withIndexLockUnlocked(func() {
		entries, err := os.ReadDir(s.archiveRootDir())
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				pruneErr = err
			}
			return
		}
		doc := s.loadIndexUnlocked()
		dirty := false
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			id := e.Name()
			if _, verr := validateSessionID(id); verr != nil {
				continue
			}
			rep, perr := s.pruneSessionArchivesUnlocked(id, now)
			if perr != nil {
				pruneErr = perr
				return
			}
			report.RemovedFiles += rep.RemovedFiles
			report.ReclaimedBytes += rep.ReclaimedBytes
			if rep.RemovedFiles > 0 {
				if _, ok := doc.Sessions[id]; ok {
					doc.Sessions[id] = s.rebuildSummaryUnlocked(id)
					dirty = true
				}
			}
		}
		if dirty {
			s.saveIndexUnlocked(doc)
		}
	})
	return report, pruneErr
}

func (s *JSONLStore) pruneSessionArchivesUnlocked(sessionID string, now time.Time) (ArchivePruneReport, error) {
	var report ArchivePruneReport
	files, err := s.listArchiveFilesUnlocked(sessionID)
	if err != nil || len(files) == 0 {
		return report, err
	}

	excess := 0
	if s.retention.MaxFiles > 0 && len(files) > s.retention.MaxFiles {
		excess = len(files) - s.retention.MaxFiles
	}
	for i, af := range files {
		tooMany := i < excess
		tooOld := s.retention.MaxAge > 0 && now.Sub(af.modTime) > s.retention.MaxAge
		if !tooMany && !tooOld {
			continue
		}
		if err := os.Remove(af.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return report, err
		}
		report.RemovedFiles++
		report.ReclaimedBytes += af.size
	}

	// Clean up empty session archive directory when all archive files are gone.
	if remaining, err := s.listArchiveFilesUnlocked(sessionID); err == nil && len(remaining) == 0 {
		if dir, derr := s.sessionArchiveDir(sessionID); derr == nil {
			_ = os.Remove(dir)
		}
	}
	return report, nil
}
