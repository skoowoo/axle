package tool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

func TestFuncToolSchemaAndExecution(t *testing.T) {
	type AddIn struct {
		A int `json:"a" jsonschema:"first number"`
		B int `json:"b" jsonschema:"second number"`
	}
	tl := tool.NewFunc("add", "Add two integers", func(_ context.Context, in AddIn) (string, error) {
		return json.Number(string(rune('0' + in.A + in.B))).String(), nil
	}, tool.WithReadOnly())

	sp := tl.Spec()
	if !sp.ReadOnly || sp.Name != "add" {
		t.Fatalf("unexpected spec: %+v", sp)
	}
	if !strings.Contains(string(sp.InputSchema), `"first number"`) {
		t.Fatalf("expected jsonschema tag in schema: %s", sp.InputSchema)
	}
	res, err := tl.Execute(context.Background(), runtime.ToolCall{
		ID:    "c1",
		Name:  "add",
		Input: json.RawMessage(`{"a":2,"b":3}`),
	})
	if err != nil || res.IsError || res.Content != "5" {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}

	// Invalid JSON input returns a structured non-fatal tool error.
	badRes, err := tl.Execute(context.Background(), runtime.ToolCall{
		ID:    "c2",
		Name:  "add",
		Input: json.RawMessage(`{invalid`),
	})
	if err != nil || !badRes.IsError || !strings.Contains(badRes.Content, "invalid arguments") {
		t.Fatalf("expected invalid arguments tool error, got res=%+v err=%v", badRes, err)
	}
}

func TestFuncToolPropagatesSuspendError(t *testing.T) {
	type WaitIn struct {
		Task string `json:"task"`
	}
	waitTool := tool.NewFunc("wait_external", "Suspend until external callback completes", func(_ context.Context, in WaitIn) (string, error) {
		return "", runtime.Suspend("awaiting "+in.Task, map[string]any{"task": in.Task})
	})

	_, err := waitTool.Execute(context.Background(), runtime.ToolCall{
		ID:    "c1",
		Name:  "wait_external",
		Input: json.RawMessage(`{"task":"ci-job"}`),
	})
	se, ok := runtime.AsSuspendError(err)
	if !ok || se.Reason != "awaiting ci-job" || se.Payload["task"] != "ci-job" {
		t.Fatalf("expected SuspendError propagated verbatim, got err=%v se=%+v", err, se)
	}
}

func TestNewResultFuncOptionsAndRichResult(t *testing.T) {
	type EditNoteIn struct {
		Path string `json:"path" jsonschema:"Note path"`
	}
	tl := tool.NewResultFunc(
		"delete_note",
		"Delete a note and return preview image + touched locations",
		func(_ context.Context, in EditNoteIn) (runtime.ToolResult, error) {
			return runtime.ToolResult{
				Content:   "deleted " + in.Path,
				Blocks:    []runtime.ContentBlock{runtime.TextBlock("deleted"), runtime.ImageBase64Block("image/png", "AQID")},
				Locations: []runtime.Location{{Path: in.Path, Action: "write"}},
				Meta:      map[string]any{"count": 1},
			}, nil
		},
		tool.WithDestructive(),
		tool.WithConcurrency(runtime.ToolConcurrencyExclusive),
		tool.WithMeta(map[string]any{"category": "notes"}),
	)

	sp := tl.Spec()
	if sp.ReadOnly {
		t.Fatalf("expected non-readonly spec")
	}
	if !sp.Annotations.Destructive || sp.Annotations.Concurrency != runtime.ToolConcurrencyExclusive {
		t.Fatalf("unexpected annotations: %+v", sp.Annotations)
	}
	if sp.Meta["category"] != "notes" {
		t.Fatalf("expected custom meta category=notes, got %+v", sp.Meta)
	}

	res, err := tl.Execute(context.Background(), runtime.ToolCall{
		ID:    "call-99",
		Name:  "delete_note",
		Input: json.RawMessage(`{"path":"notes/a.md"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("Execute failed: res=%+v err=%v", res, err)
	}
	if res.ToolCallID != "call-99" || res.Name != "delete_note" {
		t.Fatalf("expected ToolCallID/Name populated, got %+v", res)
	}
	if !res.HasImages() || len(res.Locations) != 1 || res.Locations[0].Path != "notes/a.md" || res.Meta["count"] != 1 {
		t.Fatalf("expected rich ToolResult preserved, got %+v", res)
	}
}
