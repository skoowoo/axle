package output

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unicode/utf8"
)

const (
	// DefaultMaxSpillBytes caps spilled artifact files when ArtifactDir is set
	// and MaxSpillBytes is 0 (prevents runaway commands from filling the disk).
	DefaultMaxSpillBytes = 10 * 1024 * 1024
)

// BudgetConfig controls optional output bounding, ANSI sanitization, and lazy
// artifact spilling.
//
// The zero value performs NO truncation, NO spilling, and NO sanitization
// (faithful raw capture). Hosts opt into whichever OOM/truncation mechanisms
// match their own policy.
type BudgetConfig struct {
	// MaxBytes caps total captured bytes (split evenly between head and tail).
	// 0 means unlimited.
	MaxBytes int
	// MaxLines caps total captured lines (split evenly between head and tail lines).
	// 0 means unlimited. May be used alone or combined with MaxBytes.
	MaxLines int
	// ArtifactDir, when non-empty, enables lazy creation of a complete output
	// artifact file in this directory only when output actually overflows
	// MaxBytes or MaxLines (zero disk I/O when output fits within budget).
	ArtifactDir string
	// MaxSpillBytes caps the size of a spilled artifact file.
	// 0 defaults to DefaultMaxSpillBytes (10 MiB); < 0 disables the cap.
	MaxSpillBytes int64
	// Sanitize strips ANSI escape codes and CR progress overwrites when finalizing.
	Sanitize bool
	// DisableMarker omits the inline "... [agsh: omitted ...] ..." marker from
	// Snapshot.Text when truncated, letting the host format truncation notices.
	DisableMarker bool
}

// Snapshot is the immutable summary returned by BudgetWriter.Finalize.
type Snapshot struct {
	Text           string `json:"text"`
	TotalBytes     int64  `json:"total_bytes"`
	TotalLines     int64  `json:"total_lines"`
	Truncated      bool   `json:"truncated,omitempty"`
	OmittedBytes   int64  `json:"omitted_bytes,omitempty"`
	OmittedLines   int64  `json:"omitted_lines,omitempty"`
	ArtifactPath   string `json:"artifact_path,omitempty"`
	SpillTruncated bool   `json:"spill_truncated,omitempty"`
}

// BudgetWriter is a concurrent-safe io.Writer supporting optional byte limits,
// line limits, ANSI/CR sanitization, and lazy disk spilling.
type BudgetWriter struct {
	mu  sync.Mutex
	cfg BudgetConfig

	byteLimited bool
	lineLimited bool

	// Byte-capture / unbounded state.
	headBytes int
	tailBytes int
	head      []byte
	tail      []byte // fixed-size ring buffer
	tailPos   int
	tailCount int

	// Line-only capture state (used when lineLimited && !byteLimited).
	headLinesLimit int
	tailLinesLimit int
	headLines      [][]byte
	tailLines      [][]byte // fixed-size ring buffer
	tailLinePos    int
	tailLineCount  int
	partialLine    []byte
	droppedLines   int64

	totalBytes int64
	totalLines int64
	truncated  bool

	spillFile      *os.File
	spillBuf       *bufio.Writer
	spillPath      string
	spillWritten   int64
	spillTruncated bool
	spillFailed    bool
}

// NewBudgetWriter creates a new BudgetWriter.
// A zero BudgetConfig captures all bytes without truncation, spilling, or sanitization.
func NewBudgetWriter(cfg BudgetConfig) *BudgetWriter {
	if cfg.MaxBytes < 0 {
		cfg.MaxBytes = 0
	}
	if cfg.MaxLines < 0 {
		cfg.MaxLines = 0
	}
	if cfg.MaxSpillBytes == 0 {
		cfg.MaxSpillBytes = DefaultMaxSpillBytes
	}

	w := &BudgetWriter{
		cfg:         cfg,
		byteLimited: cfg.MaxBytes > 0,
		lineLimited: cfg.MaxLines > 0,
	}
	if w.byteLimited {
		w.headBytes = cfg.MaxBytes - cfg.MaxBytes/2
		w.tailBytes = cfg.MaxBytes - w.headBytes
	}
	if w.lineLimited {
		w.headLinesLimit = cfg.MaxLines - cfg.MaxLines/2
		w.tailLinesLimit = cfg.MaxLines - w.headLinesLimit
	}
	return w
}

// Write implements io.Writer. It is safe for concurrent writes (e.g. background jobs
// in mvdan.cc/sh/v3/interp).
func (w *BudgetWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.totalBytes += int64(len(p))
	for _, b := range p {
		if b == '\n' {
			w.totalLines++
		}
	}

	// Unbounded fast path: capture faithfully with no truncation or spilling.
	if !w.byteLimited && !w.lineLimited {
		w.head = append(w.head, p...)
		return len(p), nil
	}

	// Line-only bounding path.
	if !w.byteLimited && w.lineLimited {
		w.writeLinesLocked(p)
		return len(p), nil
	}

	// Byte-bounded path (with optional MaxLines applied at Finalize).
	budget := int64(w.headBytes + w.tailBytes)
	if w.spillBuf != nil {
		w.writeSpillLocked(p)
	} else if !w.truncated && w.totalBytes > budget {
		w.truncated = true
		if w.cfg.ArtifactDir != "" && !w.spillFailed {
			// Before updating buffers, head + tail[:tailCount] holds all prior bytes.
			w.openSpillFromByteBuffersLocked(p)
		}
	}

	remaining := p
	if len(w.head) < w.headBytes {
		space := w.headBytes - len(w.head)
		if len(remaining) <= space {
			w.head = append(w.head, remaining...)
			return len(p), nil
		}
		w.head = append(w.head, remaining[:space]...)
		remaining = remaining[space:]
	}
	if len(remaining) > 0 {
		w.writeTailLocked(remaining)
	}
	return len(p), nil
}

func (w *BudgetWriter) writeLinesLocked(p []byte) {
	if w.spillBuf != nil {
		w.writeSpillLocked(p)
	}

	rest := p
	for len(rest) > 0 {
		idx := bytes.IndexByte(rest, '\n')
		if idx < 0 {
			w.partialLine = append(w.partialLine, rest...)
			break
		}
		line := make([]byte, len(w.partialLine)+idx+1)
		copy(line, w.partialLine)
		copy(line[len(w.partialLine):], rest[:idx+1])
		w.partialLine = w.partialLine[:0]
		rest = rest[idx+1:]

		w.pushLineLocked(line, rest)
	}
}

func (w *BudgetWriter) pushLineLocked(line []byte, remainingAfterLine []byte) {
	if len(w.headLines) < w.headLinesLimit {
		w.headLines = append(w.headLines, line)
		return
	}
	if w.tailLinesLimit == 0 {
		w.onLineOverflowLocked(line, remainingAfterLine)
		w.droppedLines++
		return
	}
	if w.tailLineCount == w.tailLinesLimit {
		w.onLineOverflowLocked(line, remainingAfterLine)
		w.droppedLines++
	}
	if w.tailLines == nil {
		w.tailLines = make([][]byte, w.tailLinesLimit)
	}
	w.tailLines[w.tailLinePos] = line
	w.tailLinePos = (w.tailLinePos + 1) % w.tailLinesLimit
	if w.tailLineCount < w.tailLinesLimit {
		w.tailLineCount++
	}
}

func (w *BudgetWriter) onLineOverflowLocked(triggerLine, remainingAfterLine []byte) {
	if w.truncated {
		return
	}
	w.truncated = true
	if w.cfg.ArtifactDir == "" || w.spillFailed || w.spillBuf != nil {
		return
	}
	if !w.createSpillFileLocked() {
		return
	}
	for _, l := range w.headLines {
		w.writeSpillLocked(l)
	}
	for _, l := range w.tailLinesOrderedLocked() {
		w.writeSpillLocked(l)
	}
	w.writeSpillLocked(triggerLine)
	w.writeSpillLocked(remainingAfterLine)
}

func (w *BudgetWriter) tailLinesOrderedLocked() [][]byte {
	if w.tailLineCount == 0 {
		return nil
	}
	out := make([][]byte, 0, w.tailLineCount)
	if w.tailLineCount < len(w.tailLines) {
		out = append(out, w.tailLines[:w.tailLineCount]...)
		return out
	}
	out = append(out, w.tailLines[w.tailLinePos:]...)
	out = append(out, w.tailLines[:w.tailLinePos]...)
	return out
}

func (w *BudgetWriter) createSpillFileLocked() bool {
	dir := w.cfg.ArtifactDir
	if dir == "" {
		return false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.spillFailed = true
		return false
	}
	f, err := os.CreateTemp(dir, "agsh-*.log")
	if err != nil {
		w.spillFailed = true
		return false
	}
	w.spillFile = f
	w.spillBuf = bufio.NewWriterSize(f, 32*1024)
	w.spillPath = filepath.Clean(f.Name())
	return true
}

func (w *BudgetWriter) openSpillFromByteBuffersLocked(incoming []byte) {
	if !w.createSpillFileLocked() {
		return
	}
	w.writeSpillLocked(w.head)
	if w.tailCount > 0 {
		w.writeSpillLocked(w.tailBytesLocked())
	}
	w.writeSpillLocked(incoming)
}

func (w *BudgetWriter) writeSpillLocked(p []byte) {
	if w.spillBuf == nil || w.spillFailed || len(p) == 0 {
		return
	}
	toWrite := p
	if w.cfg.MaxSpillBytes > 0 {
		rem := w.cfg.MaxSpillBytes - w.spillWritten
		if rem <= 0 {
			w.spillTruncated = true
			return
		}
		if int64(len(toWrite)) > rem {
			toWrite = toWrite[:rem]
			w.spillTruncated = true
		}
	}
	n, err := w.spillBuf.Write(toWrite)
	w.spillWritten += int64(n)
	if err != nil {
		w.spillFailed = true
	}
}

func (w *BudgetWriter) writeTailLocked(p []byte) {
	capTail := w.tailBytes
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

func (w *BudgetWriter) closeSpillLocked() {
	if w.spillBuf != nil {
		_ = w.spillBuf.Flush()
		w.spillBuf = nil
	}
	if w.spillFile != nil {
		_ = w.spillFile.Close()
		w.spillFile = nil
	}
}

// Finalize flushes and closes any spilled artifact file and produces the final
// Snapshot.
func (w *BudgetWriter) Finalize() Snapshot {
	w.mu.Lock()
	defer w.mu.Unlock()

	// Line-only path.
	if !w.byteLimited && w.lineLimited {
		return w.finalizeLinesLocked()
	}

	// Unbounded path.
	if !w.byteLimited && !w.lineLimited {
		raw := w.head
		if w.cfg.Sanitize {
			raw = Sanitize(raw)
		}
		return Snapshot{
			Text:       string(raw),
			TotalBytes: w.totalBytes,
			TotalLines: w.totalLines,
		}
	}

	// Byte-bounded path.
	if !w.truncated {
		full := w.head
		if w.tailCount > 0 {
			tail := w.tailBytesLocked()
			combined := make([]byte, len(w.head)+len(tail))
			copy(combined, w.head)
			copy(combined[len(w.head):], tail)
			full = combined
		}
		// Check optional MaxLines even when bytes fit within budget.
		if w.lineLimited {
			lines := splitLinesKeepNewline(full)
			if len(lines) > w.cfg.MaxLines {
				if w.cfg.ArtifactDir != "" && !w.spillFailed && w.spillBuf == nil {
					if w.createSpillFileLocked() {
						w.writeSpillLocked(full)
					}
				}
				w.closeSpillLocked()
				headBytes := joinLines(lines[:w.headLinesLimit])
				var tailBytes []byte
				if w.tailLinesLimit > 0 {
					tailBytes = joinLines(lines[len(lines)-w.tailLinesLimit:])
				}
				omittedLines := int64(len(lines) - w.headLinesLimit - w.tailLinesLimit)
				return w.buildTruncatedSnapshotLocked(headBytes, tailBytes, omittedLines, false)
			}
		}

		w.closeSpillLocked()
		if w.cfg.Sanitize {
			full = Sanitize(full)
		}
		return Snapshot{
			Text:       string(full),
			TotalBytes: w.totalBytes,
			TotalLines: w.totalLines,
		}
	}

	w.closeSpillLocked()
	head := w.head
	tail := w.tailBytesLocked()
	if w.lineLimited {
		if hLines := splitLinesKeepNewline(head); len(hLines) > w.headLinesLimit {
			head = joinLines(hLines[:w.headLinesLimit])
		}
		if tLines := splitLinesKeepNewline(tail); len(tLines) > w.tailLinesLimit {
			if w.tailLinesLimit == 0 {
				tail = nil
			} else {
				tail = joinLines(tLines[len(tLines)-w.tailLinesLimit:])
			}
		}
	}
	return w.buildTruncatedSnapshotLocked(head, tail, 0, true)
}

func (w *BudgetWriter) finalizeLinesLocked() Snapshot {
	if len(w.partialLine) > 0 {
		p := make([]byte, len(w.partialLine))
		copy(p, w.partialLine)
		w.partialLine = w.partialLine[:0]
		w.pushLineLocked(p, nil)
	}
	w.closeSpillLocked()

	if !w.truncated {
		all := make([]byte, 0, w.totalBytes)
		for _, l := range w.headLines {
			all = append(all, l...)
		}
		for _, l := range w.tailLinesOrderedLocked() {
			all = append(all, l...)
		}
		if w.cfg.Sanitize {
			all = Sanitize(all)
		}
		return Snapshot{
			Text:       string(all),
			TotalBytes: w.totalBytes,
			TotalLines: w.totalLines,
		}
	}

	head := joinLines(w.headLines)
	tail := joinLines(w.tailLinesOrderedLocked())
	return w.buildTruncatedSnapshotLocked(head, tail, w.droppedLines, false)
}

func (w *BudgetWriter) buildTruncatedSnapshotLocked(head, tail []byte, omittedLines int64, trimUTF8 bool) Snapshot {
	if trimUTF8 {
		head = trimUTF8End(head)
		tail = trimUTF8Start(tail)
	}
	omittedBytes := w.totalBytes - int64(len(head)) - int64(len(tail))
	if omittedBytes < 0 {
		omittedBytes = 0
	}

	if w.cfg.Sanitize {
		head = Sanitize(head)
		tail = Sanitize(tail)
	}

	var marker string
	if !w.cfg.DisableMarker {
		switch {
		case omittedLines > 0 && w.spillPath != "":
			marker = fmt.Sprintf("\n... [agsh: omitted %d lines / %d bytes (total %d bytes, %d lines); full output saved to %s] ...\n",
				omittedLines, omittedBytes, w.totalBytes, w.totalLines, w.spillPath)
		case omittedLines > 0:
			marker = fmt.Sprintf("\n... [agsh: omitted %d lines / %d bytes (total %d bytes, %d lines)] ...\n",
				omittedLines, omittedBytes, w.totalBytes, w.totalLines)
		case w.spillPath != "":
			marker = fmt.Sprintf("\n... [agsh: omitted %d bytes (total %d bytes, %d lines); full output saved to %s] ...\n",
				omittedBytes, w.totalBytes, w.totalLines, w.spillPath)
		default:
			marker = fmt.Sprintf("\n... [agsh: omitted %d bytes (total %d bytes, %d lines)] ...\n",
				omittedBytes, w.totalBytes, w.totalLines)
		}
	}

	buf := make([]byte, 0, len(head)+len(marker)+len(tail))
	buf = append(buf, head...)
	buf = append(buf, marker...)
	buf = append(buf, tail...)

	return Snapshot{
		Text:           string(buf),
		TotalBytes:     w.totalBytes,
		TotalLines:     w.totalLines,
		Truncated:      true,
		OmittedBytes:   omittedBytes,
		OmittedLines:   omittedLines,
		ArtifactPath:   w.spillPath,
		SpillTruncated: w.spillTruncated,
	}
}

func splitLinesKeepNewline(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	var lines [][]byte
	for len(b) > 0 {
		idx := bytes.IndexByte(b, '\n')
		if idx < 0 {
			lines = append(lines, b)
			break
		}
		lines = append(lines, b[:idx+1])
		b = b[idx+1:]
	}
	return lines
}

func joinLines(lines [][]byte) []byte {
	n := 0
	for _, l := range lines {
		n += len(l)
	}
	if n == 0 {
		return nil
	}
	out := make([]byte, 0, n)
	for _, l := range lines {
		out = append(out, l...)
	}
	return out
}

// trimUTF8End drops a trailing incomplete UTF-8 rune (up to 3 bytes) without
// touching valid runes or standalone invalid bytes.
func trimUTF8End(b []byte) []byte {
	n := len(b)
	if n == 0 {
		return b
	}
	i := n - 1
	for i > 0 && n-i < 4 && !utf8.RuneStart(b[i]) {
		i--
	}
	if utf8.RuneStart(b[i]) && !utf8.FullRune(b[i:]) {
		return b[:i]
	}
	return b
}

// trimUTF8Start drops leading UTF-8 continuation bytes (up to 3 bytes) left
// over from slicing into the middle of a multi-byte rune.
func trimUTF8Start(b []byte) []byte {
	i := 0
	for i < len(b) && i < 3 && !utf8.RuneStart(b[i]) {
		i++
	}
	return b[i:]
}
