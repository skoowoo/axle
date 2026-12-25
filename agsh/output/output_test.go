package output

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "hello world\nline2\n", "hello world\nline2\n"},
		{"csi_color", "\x1b[32mPASS\x1b[0m ok\n", "PASS ok\n"},
		{"osc_title", "\x1b]0;my-title\x07ready\n", "ready\n"},
		{"osc_st", "\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\\n", "link\n"},
		{"crlf", "a\r\nb\r\n", "a\nb\n"},
		{"progress_overwrite", "10%\r50%\r100% done\nnext\n", "100% done\nnext\n"},
		{"mixed", "\x1b[1mDownloading 20%\r\x1b[32mDownloading 100%\x1b[0m\n", "Downloading 100%\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeString(tc.in); got != tc.want {
				t.Fatalf("SanitizeString(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestBudgetWriterNoOverflowZeroSpill(t *testing.T) {
	dir := t.TempDir()
	bw := NewBudgetWriter(BudgetConfig{
		MaxBytes:    256,
		ArtifactDir: dir,
		Sanitize:    true,
	})

	_, _ = bw.Write([]byte("\x1b[31mhello\x1b[0m\n"))
	snap := bw.Finalize()

	if snap.Truncated {
		t.Fatalf("should not truncate small output")
	}
	if snap.ArtifactPath != "" {
		t.Fatalf("should not create artifact file when not truncated, got %q", snap.ArtifactPath)
	}
	if snap.Text != "hello\n" {
		t.Fatalf("got %q, want %q", snap.Text, "hello\n")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("expected zero files in artifact dir, found %d", len(entries))
	}
}

func TestBudgetWriterOverflowHeadTailAndSpill(t *testing.T) {
	dir := t.TempDir()
	bw := NewBudgetWriter(BudgetConfig{
		MaxBytes:    64,
		ArtifactDir: dir,
		Sanitize:    true,
	})

	var full bytes.Buffer
	for i := 0; i < 200; i++ {
		line := "LINE_" + strings.Repeat("x", 10) + "\n"
		if i == 0 {
			line = "HEAD_MARKER_START_0000000000000\n"
		}
		if i == 199 {
			line = "TAIL_MARKER_FINISH_999999999999\n"
		}
		full.WriteString(line)
		_, _ = bw.Write([]byte(line))
	}

	snap := bw.Finalize()
	if !snap.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if snap.TotalBytes != int64(full.Len()) {
		t.Fatalf("TotalBytes=%d, want %d", snap.TotalBytes, full.Len())
	}
	if snap.TotalLines != 200 {
		t.Fatalf("TotalLines=%d, want 200", snap.TotalLines)
	}
	if !strings.Contains(snap.Text, "HEAD_MARKER_START") {
		t.Fatalf("missing head marker in %q", snap.Text)
	}
	if !strings.Contains(snap.Text, "TAIL_MARKER_FINISH") {
		t.Fatalf("missing tail marker in %q", snap.Text)
	}
	if snap.ArtifactPath == "" {
		t.Fatalf("expected ArtifactPath to be populated")
	}
	spilled, err := os.ReadFile(snap.ArtifactPath)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if !bytes.Equal(spilled, full.Bytes()) {
		t.Fatalf("spilled artifact size=%d, want=%d", len(spilled), full.Len())
	}
}

func TestBudgetWriterConcurrent(t *testing.T) {
	bw := NewBudgetWriter(BudgetConfig{
		MaxBytes: 512,
	})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_, _ = bw.Write([]byte("concurrent line\n"))
			}
		}()
	}
	wg.Wait()
	snap := bw.Finalize()
	if snap.TotalLines != 800 {
		t.Fatalf("TotalLines=%d, want 800", snap.TotalLines)
	}
}

func TestBudgetWriterZeroValueIsUnboundedAndRaw(t *testing.T) {
	bw := NewBudgetWriter(BudgetConfig{})
	payload := "\x1b[32m" + strings.Repeat("a", 64*1024) + "\x1b[0m\n"
	_, _ = bw.Write([]byte(payload))
	snap := bw.Finalize()

	if snap.Truncated {
		t.Fatalf("zero BudgetConfig must not truncate")
	}
	if snap.ArtifactPath != "" {
		t.Fatalf("zero BudgetConfig must not spill, got %q", snap.ArtifactPath)
	}
	if snap.Text != payload {
		t.Fatalf("zero BudgetConfig must preserve raw output verbatim (len=%d want=%d)", len(snap.Text), len(payload))
	}
}

func TestBudgetWriterNoFalseTruncationBetweenHeadAndTotalBudget(t *testing.T) {
	dir := t.TempDir()
	bw := NewBudgetWriter(BudgetConfig{
		MaxBytes:    64,
		ArtifactDir: dir,
	})

	// 48 bytes > HeadBytes (32), but <= HeadBytes+TailBytes (64): zero bytes omitted!
	payload := strings.Repeat("0123456789abcdef", 3) // 48 bytes
	_, _ = bw.Write([]byte(payload[:40]))
	_, _ = bw.Write([]byte(payload[40:]))
	snap := bw.Finalize()

	if snap.Truncated {
		t.Fatalf("expected Truncated=false when total <= HeadBytes+TailBytes, got %+v", snap)
	}
	if snap.OmittedBytes != 0 {
		t.Fatalf("expected OmittedBytes=0, got %d", snap.OmittedBytes)
	}
	if snap.ArtifactPath != "" {
		t.Fatalf("expected no spill file when not truncated, got %q", snap.ArtifactPath)
	}
	if snap.Text != payload {
		t.Fatalf("output corrupted: got %q, want %q", snap.Text, payload)
	}
}

func TestBudgetWriterMaxLinesAndSpill(t *testing.T) {
	dir := t.TempDir()
	bw := NewBudgetWriter(BudgetConfig{
		MaxLines:    4,
		ArtifactDir: dir,
	})

	var full bytes.Buffer
	for i := 1; i <= 10; i++ {
		line := fmt.Sprintf("line-%02d\n", i)
		full.WriteString(line)
		_, _ = bw.Write([]byte(line))
	}
	snap := bw.Finalize()

	if !snap.Truncated || snap.OmittedLines != 6 {
		t.Fatalf("expected Truncated=true OmittedLines=6, got %+v", snap)
	}
	if !strings.Contains(snap.Text, "line-01\nline-02\n") || !strings.Contains(snap.Text, "line-09\nline-10\n") {
		t.Fatalf("missing head/tail lines in %q", snap.Text)
	}
	if strings.Contains(snap.Text, "line-05") {
		t.Fatalf("middle line should be omitted: %q", snap.Text)
	}
	spilled, err := os.ReadFile(snap.ArtifactPath)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if !bytes.Equal(spilled, full.Bytes()) {
		t.Fatalf("spilled mismatch: got %d bytes, want %d bytes", len(spilled), full.Len())
	}
}

func TestBudgetWriterUTF8BoundaryAndDisableMarker(t *testing.T) {
	// Each Chinese rune is 3 bytes; MaxBytes=14 (7 head + 7 tail) cuts right in the middle of runes.
	bw := NewBudgetWriter(BudgetConfig{
		MaxBytes:      14,
		DisableMarker: true,
	})
	_, _ = bw.Write([]byte(strings.Repeat("你好世界", 10)))
	snap := bw.Finalize()

	if !snap.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if !utf8.ValidString(snap.Text) {
		t.Fatalf("truncated output must remain valid UTF-8: %q", snap.Text)
	}
	if strings.Contains(snap.Text, "agsh: omitted") {
		t.Fatalf("DisableMarker=true must omit inline marker: %q", snap.Text)
	}
}

func TestBudgetWriterMaxSpillBytesCap(t *testing.T) {
	dir := t.TempDir()
	bw := NewBudgetWriter(BudgetConfig{
		MaxBytes:      32,
		ArtifactDir:   dir,
		MaxSpillBytes: 100,
	})
	_, _ = bw.Write(bytes.Repeat([]byte("A"), 500))
	snap := bw.Finalize()

	if !snap.Truncated || !snap.SpillTruncated {
		t.Fatalf("expected Truncated=true and SpillTruncated=true, got %+v", snap)
	}
	info, err := os.Stat(snap.ArtifactPath)
	if err != nil {
		t.Fatalf("stat artifact: %v", err)
	}
	if info.Size() != 100 {
		t.Fatalf("spilled file size=%d, want 100", info.Size())
	}
}

func BenchmarkSanitizeCleanFastPath(b *testing.B) {
	data := bytes.Repeat([]byte("clean output line from build tool\n"), 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := Sanitize(data)
		if len(out) != len(data) {
			b.Fatal("unexpected")
		}
	}
}

func BenchmarkSanitizeANSI(b *testing.B) {
	data := bytes.Repeat([]byte("\x1b[32mPASS\x1b[0m pkg/foo 0.01s\n"), 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := Sanitize(data)
		if len(out) == 0 {
			b.Fatal("unexpected")
		}
	}
}
