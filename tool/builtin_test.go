package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

func TestGlobAndGrepReportMatchCounts(t *testing.T) {
	fs := workspace.NewMemFS(map[string]string{
		"/a.go": "package a\nfunc Hello() {}\n",
		"/b.go": "package b\nfunc Hello() {}\n",
		"/c.md": "hello\n",
	})

	glob, err := (&GlobTool{FS: fs}).Execute(context.Background(), runtime.ToolCall{
		ID:    "g1",
		Name:  "glob",
		Input: json.RawMessage(`{"pattern":"*.go"}`),
	})
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if !strings.Contains(glob.Content, "(2 files)") {
		t.Fatalf("expected glob count, got %q", glob.Content)
	}

	grep, err := (&GrepTool{FS: fs}).Execute(context.Background(), runtime.ToolCall{
		ID:    "g2",
		Name:  "grep",
		Input: json.RawMessage(`{"pattern":"Hello"}`),
	})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(grep.Content, "(2 matches)") {
		t.Fatalf("expected grep count, got %q", grep.Content)
	}
}

func TestGrepHonorsLimitAndGitignore(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("Hello\nHello\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "skip.log"), []byte("Hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := (&GrepTool{FS: workspace.NewLocalFS(root)}).Execute(context.Background(), runtime.ToolCall{
		ID:    "g3",
		Name:  "grep",
		Input: json.RawMessage(`{"pattern":"Hello","limit":2}`),
	})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if strings.Contains(res.Content, "skip.log") {
		t.Fatalf("grep searched ignored file: %q", res.Content)
	}
	if !strings.Contains(res.Content, "(2 matches)") || !strings.Contains(res.Content, "limit reached") {
		t.Fatalf("expected limited grep output, got %q", res.Content)
	}
}

func TestGrepCancel(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 50; i++ {
		name := filepath.Join(root, strings.Repeat("a", 1)+string(rune('a'+i%26))+".txt")
		if err := os.WriteFile(name, []byte(strings.Repeat("needle\n", 200)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := (&GrepTool{FS: workspace.NewLocalFS(root)}).Execute(ctx, runtime.ToolCall{
		ID:    "g4",
		Name:  "grep",
		Input: json.RawMessage(`{"pattern":"needle"}`),
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected cancelled grep to fail, got %q", res.Content)
	}
}

func TestGrepCancelDuringScan(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 80; i++ {
		name := filepath.Join(root, filepath.Join("d", string(rune('a'+i%26))+string(rune('a'+i/26))+".txt"))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(strings.Repeat("needle\n", 400)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
	defer cancel()
	res, err := (&GrepTool{FS: workspace.NewLocalFS(root)}).Execute(ctx, runtime.ToolCall{
		ID:    "g5",
		Name:  "grep",
		Input: json.RawMessage(`{"pattern":"needle","limit":10000}`),
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected cancellation error, got %q", res.Content)
	}
}

func TestReadStreamsLineWindow(t *testing.T) {
	fs := workspace.NewMemFS(map[string]string{
		"/note.md": "one\ntwo\nthree\nfour\n",
	})
	res, err := (&ReadTool{FS: fs}).Execute(context.Background(), runtime.ToolCall{
		ID:    "r1",
		Name:  "read",
		Input: json.RawMessage(`{"path":"note.md","offset":2,"limit":2}`),
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(res.Content, "2: two\n") || !strings.Contains(res.Content, "3: three\n") {
		t.Fatalf("unexpected read window: %q", res.Content)
	}
	if strings.Contains(res.Content, "1: one") || strings.Contains(res.Content, "4: four") {
		t.Fatalf("read window leaked extra lines: %q", res.Content)
	}
	if !strings.Contains(res.Content, "... (1 more lines)") {
		t.Fatalf("expected remaining line count, got %q", res.Content)
	}
}

func TestReadImageReturnsMultimodalBlock(t *testing.T) {
	pngBytes := "\x89PNG\r\n\x1a\nfake-png-payload"
	fs := workspace.NewMemFS(map[string]string{
		"/shot.png": pngBytes,
	})
	res, err := (&ReadTool{FS: fs}).Execute(context.Background(), runtime.ToolCall{
		ID:    "img1",
		Name:  "read",
		Input: json.RawMessage(`{"path":"shot.png"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("read image failed: %+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "image/png") {
		t.Fatalf("unexpected text summary: %q", res.Content)
	}
	if !res.HasImages() {
		t.Fatalf("expected multimodal image block in ToolResult.Blocks, got %+v", res)
	}
}

func TestReadDirectoryReturnsHelpfulError(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := (&ReadTool{FS: workspace.NewLocalFS(root)}).Execute(context.Background(), runtime.ToolCall{
		ID:    "rd1",
		Name:  "read",
		Input: json.RawMessage(`{"path":"sub"}`),
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "is a directory") {
		t.Fatalf("expected helpful directory error, got %+v", res)
	}
}

func TestReadCapsPostLimitScanOnLargeFile(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxReadCountLines+250; i++ {
		b.WriteString("line\n")
	}
	fs := workspace.NewMemFS(map[string]string{"/big.log": b.String()})
	res, err := (&ReadTool{FS: fs}).Execute(context.Background(), runtime.ToolCall{
		ID:    "rb1",
		Name:  "read",
		Input: json.RawMessage(`{"path":"big.log","offset":1,"limit":5}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("read failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "more than 2000 additional lines; use offset=6") {
		t.Fatalf("expected bounded continuation notice, got %q", res.Content)
	}
}

func TestEditPreservesFileModeAndRejectsEmptyOldText(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	et := &EditTool{FS: workspace.NewLocalFS(root)}

	// Reject empty old_text in edits array.
	badRes, err := et.Execute(context.Background(), runtime.ToolCall{
		ID:    "e0",
		Name:  "edit",
		Input: json.RawMessage(`{"path":"run.sh","edits":[{"old_text":"","new_text":"x"}]}`),
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !badRes.IsError || !strings.Contains(badRes.Content, "must not be empty") {
		t.Fatalf("expected empty old_text error, got %+v", badRes)
	}

	// Preserve 0o755 executable bit on edit.
	res, err := et.Execute(context.Background(), runtime.ToolCall{
		ID:    "e1",
		Name:  "edit",
		Input: json.RawMessage(`{"path":"run.sh","old_text":"echo old","new_text":"echo new"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("edit failed: res=%+v err=%v", res, err)
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("expected mode 0755 preserved after edit, got %04o", got)
	}
}
