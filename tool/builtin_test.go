package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/sandbox"
)

func TestGlobAndGrepReportMatchCounts(t *testing.T) {
	fs := sandbox.NewMemFS(map[string]string{
		"/a.go": "package a\nfunc Hello() {}\n",
		"/b.go": "package b\nfunc Hello() {}\n",
		"/c.md": "hello\n",
	})

	glob, err := (&GlobTool{FS: fs}).Execute(context.Background(), agent.ToolCall{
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

	grep, err := (&GrepTool{FS: fs}).Execute(context.Background(), agent.ToolCall{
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
