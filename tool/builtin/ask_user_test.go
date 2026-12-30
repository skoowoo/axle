package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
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
