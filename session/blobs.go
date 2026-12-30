package session

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

const (
	// blobOffloadThreshold offloads large tool outputs (>16 KiB) to content-addressed blobs
	// so long-horizon JSONL files stay compact and fast to load.
	blobOffloadThreshold = 16 * 1024
	blobPreviewHead      = 2048
	blobPreviewTail      = 1024
)

func (s *JSONLStore) blobsDir() string {
	return filepath.Join(s.dir, "blobs")
}

func isValidBlobRef(ref string) bool {
	if len(ref) != 64 {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// WriteBlob writes data into the content-addressed blob store and returns its SHA-256 ref.
func (s *JSONLStore) WriteBlob(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	ref := hex.EncodeToString(sum[:])
	dir := s.blobsDir()
	target := filepath.Join(dir, ref)
	if _, err := os.Stat(target); err == nil {
		return ref, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".blob-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		if _, statErr := os.Stat(target); statErr == nil {
			return ref, nil
		}
		return "", err
	}
	return ref, nil
}

// ReadBlob implements runtime.BlobReader.
func (s *JSONLStore) ReadBlob(ref string) ([]byte, error) {
	ref = strings.TrimSpace(ref)
	if !isValidBlobRef(ref) {
		return nil, fmt.Errorf("invalid blob ref %q", ref)
	}
	return os.ReadFile(filepath.Join(s.blobsDir(), ref))
}

// ReadBlobPrefix implements runtime.BlobPrefixReader, reading at most maxBytes
// from disk so bounded recall queries never allocate unbounded multi-megabyte buffers.
func (s *JSONLStore) ReadBlobPrefix(ref string, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return s.ReadBlob(ref)
	}
	ref = strings.TrimSpace(ref)
	if !isValidBlobRef(ref) {
		return nil, fmt.Errorf("invalid blob ref %q", ref)
	}
	f, err := os.Open(filepath.Join(s.blobsDir(), ref))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, int64(maxBytes)))
}

// externalizeRecord copies rec and offloads inline base64 images and >16 KiB tool outputs
// to the content-addressed blob store so JSONL lines remain small.
func (s *JSONLStore) externalizeRecord(rec runtime.Record) (runtime.Record, error) {
	if rec.Kind != runtime.RecordMessage || rec.Message == nil {
		return rec, nil
	}
	msg := *rec.Message
	blocks := make([]runtime.ContentBlock, len(msg.Blocks))
	for i, b := range msg.Blocks {
		nb, err := s.externalizeBlock(b)
		if err != nil {
			return rec, err
		}
		blocks[i] = nb
	}
	msg.Blocks = blocks
	rec.Message = &msg
	return rec, nil
}

func (s *JSONLStore) externalizeBlock(b runtime.ContentBlock) (runtime.ContentBlock, error) {
	switch b.Type {
	case runtime.BlockImage:
		if b.ImageData != "" {
			ref, err := s.WriteBlob([]byte(b.ImageData))
			if err != nil {
				return b, err
			}
			b.BlobRef = ref
			b.ImageData = ""
		}
	case runtime.BlockToolResult:
		if b.ToolResult != nil {
			tr := *b.ToolResult
			if len(tr.Content) > blobOffloadThreshold && tr.BlobRef == "" {
				ref, err := s.WriteBlob([]byte(tr.Content))
				if err != nil {
					return b, err
				}
				tr.BlobRef = ref
				tr.ByteCount = len(tr.Content)
				tr.Content = makeBlobPreview(tr.Content)
			}
			if len(tr.Blocks) > 0 {
				sub := make([]runtime.ContentBlock, len(tr.Blocks))
				for i, sb := range tr.Blocks {
					nsb, err := s.externalizeBlock(sb)
					if err != nil {
						return b, err
					}
					sub[i] = nsb
				}
				tr.Blocks = sub
			}
			b.ToolResult = &tr
		}
	}
	return b, nil
}

func makeBlobPreview(content string) string {
	if len(content) <= blobPreviewHead+blobPreviewTail+64 {
		return content
	}
	headEnd := runtime.AlignUTF8End(content, blobPreviewHead)
	tailStart := runtime.AlignUTF8Start(content, len(content)-blobPreviewTail)
	dropped := tailStart - headEnd
	if dropped <= 0 {
		return content
	}
	return content[:headEnd] + fmt.Sprintf("\n\n... [%d bytes offloaded to session blob] ...\n\n", dropped) + content[tailStart:]
}

// hydrateActiveWindow restores externalized blobs only for records inside the active
// post-compaction window so ancient screenshots and tool dumps stay unloaded on disk.
func (s *JSONLStore) hydrateActiveWindow(records []runtime.Record) {
	if len(records) == 0 {
		return
	}
	startIdx := activeWindowStartIndex(records)
	for i := startIdx; i < len(records); i++ {
		if records[i].Kind != runtime.RecordMessage || records[i].Message == nil {
			continue
		}
		for j := range records[i].Message.Blocks {
			s.hydrateBlock(&records[i].Message.Blocks[j])
		}
	}
}

func activeWindowStartIndex(records []runtime.Record) int {
	lastCompact := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == runtime.RecordCompact {
			lastCompact = i
			break
		}
	}
	if lastCompact < 0 {
		return 0
	}
	if keep := records[lastCompact].KeepFrom; keep != "" {
		for i := lastCompact - 1; i >= 0; i-- {
			if records[i].ID == keep {
				return i
			}
		}
	}
	return lastCompact
}

// BlobGCReport summarizes one mark-and-sweep pass over the content-addressed blobs/ store.
type BlobGCReport struct {
	Referenced     int
	Removed        int
	ReclaimedBytes int64
}

// GCBlobs removes unreferenced files from the content-addressed blobs/ directory
// by scanning all live *.jsonl session logs under the store and index locks.
// Safe to run after Delete calls in long-lived servers; forked sessions sharing
// blobs are preserved because mark-and-sweep scans every live session.
func (s *JSONLStore) GCBlobs() (BlobGCReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var report BlobGCReport
	var gcErr error
	s.withIndexLockUnlocked(func() {
		blobDir := s.blobsDir()
		blobEntries, err := os.ReadDir(blobDir)
		if err != nil {
			if !os.IsNotExist(err) {
				gcErr = err
			}
			return
		}
		sessEntries, err := os.ReadDir(s.dir)
		if err != nil {
			gcErr = err
			return
		}

		referenced := make(map[string]struct{})
		for _, e := range sessEntries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".jsonl")
			recs, lerr := s.loadUnlocked(id, false)
			if lerr != nil {
				gcErr = fmt.Errorf("gc blobs: load session %q: %w", id, lerr)
				return
			}
			for i := range recs {
				collectRecordBlobRefs(&recs[i], referenced)
			}
			files, serr := s.listArchiveFilesUnlocked(id)
			if serr != nil {
				gcErr = fmt.Errorf("gc blobs: list archives %q: %w", id, serr)
				return
			}
			for _, af := range files {
				arecs, aerr := readRecordsFile(af.path, id+"/"+af.name)
				if aerr != nil {
					gcErr = fmt.Errorf("gc blobs: load archive %q/%s: %w", id, af.name, aerr)
					return
				}
				for i := range arecs {
					collectRecordBlobRefs(&arecs[i], referenced)
				}
			}
		}
		report.Referenced = len(referenced)

		for _, be := range blobEntries {
			if be.IsDir() {
				continue
			}
			name := be.Name()
			if !isValidBlobRef(name) {
				continue // skip in-flight .blob-* temp files or non-blob entries
			}
			if _, ok := referenced[name]; ok {
				continue
			}
			var size int64
			if info, serr := be.Info(); serr == nil {
				size = info.Size()
			}
			if rerr := os.Remove(filepath.Join(blobDir, name)); rerr != nil && !os.IsNotExist(rerr) {
				gcErr = rerr
				return
			}
			report.Removed++
			report.ReclaimedBytes += size
		}
	})
	return report, gcErr
}

func collectRecordBlobRefs(r *runtime.Record, dst map[string]struct{}) {
	if r == nil {
		return
	}
	if r.Message != nil {
		for i := range r.Message.Blocks {
			collectBlockBlobRefs(&r.Message.Blocks[i], dst)
		}
	}
	if r.Suspend != nil {
		for i := range r.Suspend.CompletedResults {
			collectToolResultBlobRefs(&r.Suspend.CompletedResults[i], dst)
		}
	}
}

func collectBlockBlobRefs(b *runtime.ContentBlock, dst map[string]struct{}) {
	if b == nil {
		return
	}
	if b.BlobRef != "" {
		dst[b.BlobRef] = struct{}{}
	}
	if b.ToolResult != nil {
		collectToolResultBlobRefs(b.ToolResult, dst)
	}
}

func collectToolResultBlobRefs(tr *runtime.ToolResult, dst map[string]struct{}) {
	if tr == nil {
		return
	}
	if tr.BlobRef != "" {
		dst[tr.BlobRef] = struct{}{}
	}
	for i := range tr.Blocks {
		collectBlockBlobRefs(&tr.Blocks[i], dst)
	}
}

func (s *JSONLStore) hydrateBlock(b *runtime.ContentBlock) {
	switch b.Type {
	case runtime.BlockImage:
		if b.ImageData == "" && b.BlobRef != "" {
			if data, err := s.ReadBlob(b.BlobRef); err == nil {
				b.ImageData = string(data)
			}
		}
	case runtime.BlockToolResult:
		if b.ToolResult != nil {
			if b.ToolResult.BlobRef != "" && b.ToolResult.ByteCount > len(b.ToolResult.Content) {
				if data, err := s.ReadBlob(b.ToolResult.BlobRef); err == nil {
					b.ToolResult.Content = string(data)
				}
			}
			for i := range b.ToolResult.Blocks {
				s.hydrateBlock(&b.ToolResult.Blocks[i])
			}
		}
	}
}
