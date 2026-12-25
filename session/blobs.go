package session

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	headEnd := alignUTF8End(content, blobPreviewHead)
	tailStart := alignUTF8Start(content, len(content)-blobPreviewTail)
	dropped := tailStart - headEnd
	if dropped <= 0 {
		return content
	}
	return content[:headEnd] + fmt.Sprintf("\n\n... [%d bytes offloaded to session blob] ...\n\n", dropped) + content[tailStart:]
}

func alignUTF8End(s string, idx int) int {
	if idx >= len(s) {
		return len(s)
	}
	for idx > 0 && (s[idx]&0xc0) == 0x80 {
		idx--
	}
	return idx
}

func alignUTF8Start(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	for idx < len(s) && (s[idx]&0xc0) == 0x80 {
		idx++
	}
	return idx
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
