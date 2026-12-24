package output

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"testing"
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
		HeadBytes:   128,
		TailBytes:   128,
		ArtifactDir: dir,
		SpillToFile: true,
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
		HeadBytes:   32,
		TailBytes:   32,
		ArtifactDir: dir,
		SpillToFile: true,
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
		HeadBytes: 256,
		TailBytes: 256,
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
