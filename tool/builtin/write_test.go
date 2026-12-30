package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/workspace"
)

func TestWriteToolCreatesOverwritesAndCapsSize(t *testing.T) {
	fs := workspace.NewMemFS(nil)
	wt := &WriteTool{FS: fs}

	res, err := wt.Execute(context.Background(), runtime.ToolCall{
		ID:    "w1",
		Name:  "write",
		Input: json.RawMessage(`{"path":"notes/a.txt","content":"hello"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("write failed: res=%+v err=%v", res, err)
	}
	if got := fs.Snapshot()["/notes/a.txt"]; got != "hello" {
		t.Fatalf("unexpected written content: %q", got)
	}
	if len(res.Locations) != 1 || res.Locations[0].Action != "write" {
		t.Fatalf("expected write location, got %+v", res.Locations)
	}

	// InspectResources reports exact write target.
	acc := wt.InspectResources(json.RawMessage(`{"path":"notes/a.txt","content":"x"}`))
	if len(acc) != 1 || acc[0].Path != "notes/a.txt" || acc[0].Op != runtime.ResourceWrite {
		t.Fatalf("unexpected resource inspection: %+v", acc)
	}

	// Oversized content is rejected before hitting FS.
	tooBig, _ := json.Marshal(map[string]string{
		"path":    "notes/huge.txt",
		"content": strings.Repeat("x", maxWriteBytes+1),
	})
	bigRes, err := wt.Execute(context.Background(), runtime.ToolCall{
		ID:    "w2",
		Name:  "write",
		Input: tooBig,
	})
	if err != nil || !bigRes.IsError || !strings.Contains(bigRes.Content, "too large") {
		t.Fatalf("expected oversized write error, got res=%+v err=%v", bigRes, err)
	}
}
