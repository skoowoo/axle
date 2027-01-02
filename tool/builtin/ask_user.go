package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// --- Prompter Port ---

// QuestionPrompter presents a structured question to the user (e.g. via the TUI)
// and waits for an answer.
type QuestionPrompter interface {
	Ask(ctx context.Context, req QuestionRequest) (QuestionAnswer, error)
}

// QuestionPrompterFunc adapts a function to QuestionPrompter.
type QuestionPrompterFunc func(ctx context.Context, req QuestionRequest) (QuestionAnswer, error)

func (f QuestionPrompterFunc) Ask(ctx context.Context, req QuestionRequest) (QuestionAnswer, error) {
	return f(ctx, req)
}

// QuestionRequest describes a clarifying question posed to the user.
type QuestionRequest struct {
	Question      string           `json:"question"`
	Options       []QuestionOption `json:"options,omitempty"`
	AllowFreeform bool             `json:"allow_freeform,omitempty"`
}

// QuestionOption is one selectable choice presented by ask_user.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// QuestionAnswer holds the user's response to a QuestionRequest.
type QuestionAnswer struct {
	Selected  string `json:"selected,omitempty"`
	Freeform  string `json:"freeform,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
}

// --- AskUserTool ---

// AskUserTool lets the model clarify ambiguous intent or confirm a plan before
// executing high-impact operations.
type AskUserTool struct {
	Prompter QuestionPrompter
}

// NewAskUserTool creates an ask_user tool backed by prompter.
func NewAskUserTool(prompter QuestionPrompter) *AskUserTool {
	return &AskUserTool{Prompter: prompter}
}

func (t *AskUserTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "ask_user",
		Description: "Ask the user a brief clarifying question with optional choices before taking ambiguous, high-impact, or irreversible actions (e.g. splitting commits, destructive git operations, or choosing between approaches).",
		ReadOnly:    true,
		Annotations: runtime.ToolAnnotations{Interactive: true},
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"question": {"type": "string", "description": "Clear, concise question for the user"},
				"options": {
					"type": "array",
					"description": "Optional selectable choices (put the recommended option first)",
					"items": {
						"type": "object",
						"properties": {
							"label": {"type": "string", "description": "Short option label"},
							"description": {"type": "string", "description": "Optional brief explanation"}
						},
						"required": ["label"]
					}
				},
				"allow_freeform": {"type": "boolean", "description": "Allow the user to type a custom answer (defaults to true)"}
			},
			"required": ["question"]
		}`),
	}
}

func (t *AskUserTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Question      string           `json:"question"`
		Options       []QuestionOption `json:"options"`
		AllowFreeform *bool            `json:"allow_freeform"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "ask_user", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	q := strings.TrimSpace(in.Question)
	if q == "" {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "ask_user", Content: "question is required", IsError: true}, nil
	}
	if t.Prompter == nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "ask_user", Content: "interactive user prompting is not available in this mode", IsError: true}, nil
	}

	allowFreeform := true
	if in.AllowFreeform != nil {
		allowFreeform = *in.AllowFreeform
	}
	var opts []QuestionOption
	for _, o := range in.Options {
		lbl := strings.TrimSpace(o.Label)
		if lbl == "" {
			continue
		}
		opts = append(opts, QuestionOption{
			Label:       lbl,
			Description: strings.TrimSpace(o.Description),
		})
	}
	// If no selectable options were provided, always allow freeform input so the user cannot be trapped.
	if len(opts) == 0 {
		allowFreeform = true
	}

	ans, err := t.Prompter.Ask(ctx, QuestionRequest{
		Question:      q,
		Options:       opts,
		AllowFreeform: allowFreeform,
	})
	if err != nil {
		if _, isSusp := runtime.AsSuspendError(err); isSusp {
			return runtime.ToolResult{}, err
		}
		return runtime.ToolResult{ToolCallID: call.ID, Name: "ask_user", Content: err.Error(), IsError: true}, nil
	}
	if ans.Cancelled {
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       "ask_user",
			Content:    "User cancelled the question without selecting an option. Stop and wait for further instruction.",
			IsError:    true,
		}, nil
	}
	reply := strings.TrimSpace(ans.Freeform)
	if reply == "" {
		reply = strings.TrimSpace(ans.Selected)
	}
	if reply == "" {
		reply = "(empty response)"
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "ask_user",
		Content:    fmt.Sprintf("User answered: %s", reply),
	}, nil
}
