package dispatch_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool/dispatch"
)

func TestResumeBatchRejectsNilCheckpointAndMissingApproval(t *testing.T) {
	d := dispatch.New()
	if _, _, err := d.ResumeBatch(context.Background(), runtime.ToolResumeRequest{}); err == nil {
		t.Fatal("expected error for nil checkpoint")
	}

	_, _, err := d.ResumeBatch(context.Background(), runtime.ToolResumeRequest{
		Checkpoint: &runtime.SuspendCheckpoint{
			Action: runtime.PendingAction{
				Kind:     runtime.SuspendKindApproval,
				ToolCall: runtime.ToolCall{ID: "c1", Name: "write"},
			},
		},
	})
	if err == nil {
		t.Fatal("expected error when approval resume omits Approved")
	}
}

func TestResumeBatchTruncatesInjectedToolResult(t *testing.T) {
	d := dispatch.New()
	huge := strings.Repeat("x", 40*1024)
	outcome, _, err := d.ResumeBatch(context.Background(), runtime.ToolResumeRequest{
		Checkpoint: &runtime.SuspendCheckpoint{
			Action: runtime.PendingAction{
				Kind:     runtime.SuspendKindTool,
				ToolCall: runtime.ToolCall{ID: "c1", Name: "ask_user"},
			},
			OriginalOrder: []string{"c1"},
		},
		Input: runtime.ResumeInput{
			ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "ask_user", Content: huge},
		},
		AssistantCalls: []runtime.ToolCall{{ID: "c1", Name: "ask_user"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(outcome.Blocks) != 1 || outcome.Blocks[0].ToolResult == nil {
		t.Fatalf("expected one tool result, got %+v", outcome.Blocks)
	}
	got := outcome.Blocks[0].ToolResult.Content
	if len(got) >= len(huge) || !strings.Contains(got, "bytes truncated") {
		t.Fatalf("expected truncated injected result, got len=%d", len(got))
	}
}

func TestSubAgentRejectsDestructiveTool(t *testing.T) {
	d := dispatch.New()
	tool := admissionTool{spec: runtime.ToolSpec{
		Name:        "nuke",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Annotations: runtime.ToolAnnotations{Destructive: true},
	}}
	ctx := runtime.WithSubAgentContext(context.Background(), "sub", "call-1")
	outcome, _, err := d.ExecuteBatch(ctx, runtime.ToolDispatchRequest{
		Calls:      []runtime.ToolCall{{ID: "c1", Name: "nuke", Input: json.RawMessage(`{}`)}},
		Tools:      map[string]runtime.Tool{"nuke": tool},
		Permission: allowAllChecker(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(outcome.Blocks) != 1 || outcome.Blocks[0].ToolResult == nil || !outcome.Blocks[0].ToolResult.IsError {
		t.Fatalf("expected destructive sub-agent rejection, got %+v", outcome.Blocks)
	}
	if !strings.Contains(outcome.Blocks[0].ToolResult.Content, "destructive tools are disabled inside sub-agents") {
		t.Fatalf("unexpected rejection: %q", outcome.Blocks[0].ToolResult.Content)
	}
}
