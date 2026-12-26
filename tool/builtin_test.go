package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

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
