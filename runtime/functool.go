package runtime

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
)

type FuncToolOption func(*funcToolCfg)

type funcToolCfg struct {
	readOnly bool
}

// FuncToolReadOnly marks a function tool as safe for concurrent execution and read-only policies.
func FuncToolReadOnly() FuncToolOption {
	return func(c *funcToolCfg) { c.readOnly = true }
}

type funcTool[In any] struct {
	spec ToolSpec
	fn   func(ctx context.Context, in In) (string, error)
}

// NewFuncTool creates a strongly-typed Tool whose JSON Schema is derived automatically from In.
// Use struct tags `json:"..."` and `jsonschema:"description"` to document parameters.
func NewFuncTool[In any](name, description string, fn func(ctx context.Context, in In) (string, error), opts ...FuncToolOption) Tool {
	var cfg funcToolCfg
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	schemaBytes := json.RawMessage(`{"type":"object","properties":{}}`)
	if sch, err := jsonschema.For[In](nil); err == nil {
		if b, err := json.Marshal(sch); err == nil {
			schemaBytes = b
		}
	}
	return &funcTool[In]{
		spec: ToolSpec{
			Name:        name,
			Description: description,
			InputSchema: schemaBytes,
			ReadOnly:    cfg.readOnly,
		},
		fn: fn,
	}
}

func (t *funcTool[In]) Spec() ToolSpec { return t.spec }

func (t *funcTool[In]) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	var in In
	if len(call.Input) > 0 {
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return ToolResult{
				ToolCallID: call.ID,
				Name:       t.spec.Name,
				Content:    fmt.Sprintf("invalid arguments: %v", err),
				IsError:    true,
			}, nil
		}
	}
	out, err := t.fn(ctx, in)
	if err != nil {
		return ToolResult{
			ToolCallID: call.ID,
			Name:       t.spec.Name,
			Content:    err.Error(),
			IsError:    true,
		}, nil
	}
	return ToolResult{
		ToolCallID: call.ID,
		Name:       t.spec.Name,
		Content:    out,
	}, nil
}
