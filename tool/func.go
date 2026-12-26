package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/skoowoo/axle/runtime"
)

type FuncToolOption func(*funcToolCfg)

type funcToolCfg struct {
	readOnly    bool
	destructive bool
	meta        map[string]any
}

// FuncToolReadOnly marks a function tool as safe for concurrent execution and read-only policies.
func FuncToolReadOnly() FuncToolOption {
	return func(c *funcToolCfg) { c.readOnly = true }
}

// FuncToolDestructive annotates a function tool with destructiveHint=true so standard
// permission policies require approval and sub-agents reject it structurally.
func FuncToolDestructive() FuncToolOption {
	return func(c *funcToolCfg) { c.destructive = true }
}

// FuncToolMeta merges custom metadata into the tool's ToolSpec.Meta.
func FuncToolMeta(meta map[string]any) FuncToolOption {
	return func(c *funcToolCfg) {
		if len(meta) == 0 {
			return
		}
		if c.meta == nil {
			c.meta = make(map[string]any, len(meta))
		}
		maps.Copy(c.meta, meta)
	}
}

type typedTool[In any] struct {
	spec runtime.ToolSpec
	fn   func(ctx context.Context, in In) (runtime.ToolResult, error)
}

// NewTypedTool creates a strongly-typed runtime.Tool returning a full runtime.ToolResult
// (supporting multimodal Blocks, file Locations, and Meta) with automatic JSON Schema
// generation from In and automatic ToolCallID/Name population.
func NewTypedTool[In any](name, description string, fn func(ctx context.Context, in In) (runtime.ToolResult, error), opts ...FuncToolOption) runtime.Tool {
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
	var meta map[string]any
	if len(cfg.meta) > 0 || cfg.destructive {
		meta = make(map[string]any, len(cfg.meta)+1)
		maps.Copy(meta, cfg.meta)
		if cfg.destructive {
			meta["destructiveHint"] = true
		}
	}
	return &typedTool[In]{
		spec: runtime.ToolSpec{
			Name:        name,
			Description: description,
			InputSchema: schemaBytes,
			ReadOnly:    cfg.readOnly,
			Meta:        meta,
		},
		fn: fn,
	}
}

// NewFuncTool is a text-output shorthand over NewTypedTool whose JSON Schema is derived
// automatically from In. Use struct tags `json:"..."` and `jsonschema:"description"`
// to document parameters.
func NewFuncTool[In any](name, description string, fn func(ctx context.Context, in In) (string, error), opts ...FuncToolOption) runtime.Tool {
	return NewTypedTool(name, description, func(ctx context.Context, in In) (runtime.ToolResult, error) {
		out, err := fn(ctx, in)
		if err != nil {
			return runtime.ToolResult{}, err
		}
		return runtime.ToolResult{Content: out}, nil
	}, opts...)
}

func (t *typedTool[In]) Spec() runtime.ToolSpec { return t.spec }

func (t *typedTool[In]) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in In
	if len(call.Input) > 0 {
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       t.spec.Name,
				Content:    fmt.Sprintf("invalid arguments: %v", err),
				IsError:    true,
			}, nil
		}
	}
	res, err := t.fn(ctx, in)
	if err != nil {
		if _, isSuspend := runtime.AsSuspendError(err); isSuspend {
			return runtime.ToolResult{}, err
		}
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       t.spec.Name,
			Content:    err.Error(),
			IsError:    true,
		}, nil
	}
	if res.ToolCallID == "" {
		res.ToolCallID = call.ID
	}
	if res.Name == "" {
		res.Name = t.spec.Name
	}
	return res, nil
}
