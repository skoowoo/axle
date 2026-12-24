package output

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const (
	// DefaultHeadBytes is the default head budget kept in memory before truncating.
	DefaultHeadBytes = 16 * 1024
	// DefaultTailBytes is the default tail ring-buffer budget kept when truncated.
	DefaultTailBytes = 16 * 1024
)

// BudgetConfig controls how BudgetWriter bounds in-memory output and spills
// full logs to disk on overflow.
type BudgetConfig struct {
	// HeadBytes is the maximum leading bytes kept verbatim.
	// If <= 0 and TailBytes <= 0, defaults to DefaultHeadBytes.
	HeadBytes int
	// TailBytes is the maximum trailing bytes kept in a fixed ring buffer once
	// output exceeds HeadBytes.
	TailBytes int
	// ArtifactDir is the directory where overflow artifacts are lazily created.
	// If empty, os.TempDir() is used when SpillToFile is true.
	ArtifactDir string
	// ArtifactPrefix is the filename prefix for spilled artifacts (default "agsh-out-").
	ArtifactPrefix string
	// SpillToFile enables lazy creation of a complete output file only when
	// output actually exceeds the budget (zero disk I/O for normal commands).
	SpillToFile bool
	// Sanitize strips ANSI escape codes and CR progress overwrites when finalizing.
	Sanitize bool
	// Mirror optionally forwards raw bytes to another writer (e.g. live stdout).
	Mirror io.Writer
}

// Snapshot is the immutable summary returned by BudgetWriter.Finalize.
type Snapshot struct {
	Text         string `json:"text"`
	TotalBytes   int64  `json:"total_bytes"`
	TotalLines   int64  `json:"total_lines"`
	Truncated    bool   `json:"truncated,omitempty"`
	OmittedBytes int64  `json:"omitted_bytes,omitempty"`
	ArtifactPath string `json:"artifact_path,omitempty"`
}

// BudgetWriter is a concurrent-safe io.Writer with O(HeadBytes + TailBytes)
// worst-case memory usage regardless of how many gigabytes a command emits.
type BudgetWriter struct {
	mu          sync.Mutex
	cfg         BudgetConfig
	head        []byte
	tail        []byte // fixed-size ring buffer
	tailPos     int
	tailCount   int
	totalBytes  int64
	totalLines  int64
	truncated   bool
	spillFile   *os.File
	spillBuf    *bufio.Writer
	spillPath   string
	spillFailed bool
}

// NewBudgetWriter creates a new BudgetWriter.
func NewBudgetWriter(cfg BudgetConfig) *BudgetWriter {
	if cfg.HeadBytes <= 0 && cfg.TailBytes <= 0 {
		cfg.HeadBytes = DefaultHeadBytes
		cfg.TailBytes = DefaultTailBytes
	}
	if cfg.HeadBytes < 0 {
		cfg.HeadBytes = 0
	}
	if cfg.TailBytes < 0 {
		cfg.TailBytes = 0
	}
	if cfg.ArtifactPrefix == "" {
		cfg.ArtifactPrefix = "agsh-out-"
	}
	return &BudgetWriter{
		cfg: cfg,
	}
}

// Write implements io.Writer. It is safe for concurrent writes (e.g. background jobs
// in mvdan.cc/sh/v3/interp).
func (w *BudgetWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.cfg.Mirror != nil {
		_, _ = w.cfg.Mirror.Write(p)
	}

	w.totalBytes += int64(len(p))
	for _, b := range p {
		if b == '\n' {
			w.totalLines++
		}
	}

	// If already spilling, write incoming chunk to disk.
	if w.spillBuf != nil {
		if _, err := w.spillBuf.Write(p); err != nil {
			w.spillFailed = true
		}
	}

	remaining := p
	if !w.truncated && len(w.head) < w.cfg.HeadBytes {
		space := w.cfg.HeadBytes - len(w.head)
		if len(remaining) <= space {
			w.head = append(w.head, remaining...)
			return len(p), nil
		}
		w.head = append(w.head, remaining[:space]...)
		remaining = remaining[space:]
	}

	// Budget exceeded: transition to truncated state and lazily open artifact file.
	if len(remaining) > 0 {
		if !w.truncated {
			w.truncated = true
			if w.cfg.SpillToFile && !w.spillFailed && w.spillBuf == nil {
				w.openSpillLocked(remaining)
			}
		}
		w.writeTailLocked(remaining)
	}

	return len(p), nil
}

func (w *BudgetWriter) openSpillLocked(overflow []byte) {
	dir := w.cfg.ArtifactDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.spillFailed = true
		return
	}
	f, err := os.CreateTemp(dir, w.cfg.ArtifactPrefix+"*.log")
	if err != nil {
		w.spillFailed = true
		return
	}
	bw := bufio.NewWriterSize(f, 32*1024)
	if _, err := bw.Write(w.head); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		w.spillFailed = true
		return
	}
	if _, err := bw.Write(overflow); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		w.spillFailed = true
		return
	}
	w.spillFile = f
	w.spillBuf = bw
	w.spillPath = filepath.Clean(f.Name())
}

func (w *BudgetWriter) writeTailLocked(p []byte) {
	capTail := w.cfg.TailBytes
	if capTail == 0 || len(p) == 0 {
		return
	}
	if w.tail == nil {
		w.tail = make([]byte, capTail)
	}
	if len(p) >= capTail {
		copy(w.tail, p[len(p)-capTail:])
		w.tailPos = 0
		w.tailCount = capTail
		return
	}
	first := min(len(p), capTail-w.tailPos)
	copy(w.tail[w.tailPos:], p[:first])
	if first < len(p) {
		copy(w.tail[0:], p[first:])
	}
	w.tailPos = (w.tailPos + len(p)) % capTail
	w.tailCount += len(p)
	if w.tailCount > capTail {
		w.tailCount = capTail
	}
}

func (w *BudgetWriter) tailBytesLocked() []byte {
	if w.tailCount == 0 {
		return nil
	}
	capTail := len(w.tail)
	out := make([]byte, w.tailCount)
	if w.tailCount < capTail {
		copy(out, w.tail[:w.tailCount])
		return out
	}
	first := capTail - w.tailPos
	copy(out, w.tail[w.tailPos:])
	copy(out[first:], w.tail[:w.tailPos])
	return out
}

// Finalize flushes and closes any spilled artifact file and produces the final
// agent-ready Snapshot.
func (w *BudgetWriter) Finalize() Snapshot {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.spillBuf != nil {
		_ = w.spillBuf.Flush()
		w.spillBuf = nil
	}
	if w.spillFile != nil {
		_ = w.spillFile.Close()
		w.spillFile = nil
	}

	snap := Snapshot{
		TotalBytes:   w.totalBytes,
		TotalLines:   w.totalLines,
		Truncated:    w.truncated,
		ArtifactPath: w.spillPath,
	}

	if !w.truncated {
		raw := w.head
		if w.cfg.Sanitize {
			raw = Sanitize(raw)
		}
		snap.Text = string(raw)
		return snap
	}

	head := w.head
	tail := w.tailBytesLocked()
	omitted := w.totalBytes - int64(len(head)) - int64(len(tail))
	if omitted < 0 {
		omitted = 0
	}
	snap.OmittedBytes = omitted

	if w.cfg.Sanitize {
		head = Sanitize(head)
		tail = Sanitize(tail)
	}

	var marker string
	if w.spillPath != "" {
		marker = fmt.Sprintf("\n... [agsh: omitted %d bytes (total %d bytes, %d lines); full output saved to %s] ...\n",
			omitted, w.totalBytes, w.totalLines, w.spillPath)
	} else {
		marker = fmt.Sprintf("\n... [agsh: omitted %d bytes (total %d bytes, %d lines)] ...\n",
			omitted, w.totalBytes, w.totalLines)
	}

	buf := make([]byte, 0, len(head)+len(marker)+len(tail))
	buf = append(buf, head...)
	buf = append(buf, marker...)
	buf = append(buf, tail...)
	snap.Text = string(buf)
	return snap
}
