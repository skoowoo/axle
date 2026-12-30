package builtin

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
