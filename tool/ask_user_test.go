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

func TestAskUserToolSelectionAndCancellation(t *testing.T) {
	var gotReq QuestionRequest
	tk := NewAskUserTool(QuestionPrompterFunc(func(_ context.Context, req QuestionRequest) (QuestionAnswer, error) {
		gotReq = req
		return QuestionAnswer{Selected: "Single commit"}, nil
	}))

	if !tk.Spec().ReadOnly {
		t.Fatalf("ask_user must be ReadOnly so it does not trigger a permission prompt")
	}

	res, err := tk.Execute(context.Background(), runtime.ToolCall{
		ID:   "q1",
		Name: "ask_user",
		Input: json.RawMessage(`{
			"question": "How should we commit?",
			"options": [
				{"label": "Single commit", "description": "One commit for all staged changes"},
				{"label": "Split commits", "description": "Multiple atomic commits"}
			]
		}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("ask_user failed: res=%+v err=%v", res, err)
	}
	if !gotReq.AllowFreeform || len(gotReq.Options) != 2 {
		t.Fatalf("unexpected QuestionRequest: %+v", gotReq)
	}
	if !strings.Contains(res.Content, "Single commit") {
		t.Fatalf("unexpected tool result: %q", res.Content)
	}

	// Cancellation returns IsError=true so the model stops cleanly.
	cancelTool := NewAskUserTool(QuestionPrompterFunc(func(_ context.Context, _ QuestionRequest) (QuestionAnswer, error) {
		return QuestionAnswer{Cancelled: true}, nil
	}))
	res2, err := cancelTool.Execute(context.Background(), runtime.ToolCall{
		ID:    "q2",
		Name:  "ask_user",
		Input: json.RawMessage(`{"question":"Proceed?"}`),
	})
	if err != nil || !res2.IsError || !strings.Contains(res2.Content, "cancelled") {
		t.Fatalf("expected cancelled tool error, got res=%+v err=%v", res2, err)
	}
}

func TestGrepToolContextLines(t *testing.T) {
	dir := t.TempDir()
	src := "line1\nline2\nMATCH_HERE\nline4\nline5\n"
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	gt := &GrepTool{FS: workspace.NewLocalFS(dir)}
	res, err := gt.Execute(context.Background(), runtime.ToolCall{
		ID:    "g1",
		Name:  "grep",
		Input: json.RawMessage(`{"pattern":"MATCH_HERE","context":1}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("grep failed: res=%+v err=%v", res, err)
	}
	for _, want := range []string{"sample.txt-2- line2", "sample.txt:3: MATCH_HERE", "sample.txt-4- line4"} {
		if !strings.Contains(res.Content, want) {
			t.Fatalf("expected %q in grep output:\n%s", want, res.Content)
		}
	}
	if strings.Contains(res.Content, "line1") || strings.Contains(res.Content, "line5") {
		t.Fatalf("context=1 should not include line1/line5:\n%s", res.Content)
	}
}
