// Package tool provides Axle's tool constructors and adapters (NewFunc,
// NewResultFunc, Option, WrapAgent) and organizes the tool subsystem into
// focused subpackages:
//   - tool/dispatch: pure two-phase wave scheduling, admission, truncation, and Suspend/Resume
//   - tool/builtin:  built-in workspace and ask_user tools
package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/skoowoo/axle/runtime"
)

// --- Function Tools ---

// NewFunc is a text-output shorthand over NewResultFunc whose JSON Schema is derived
// automatically from In. Use struct tags `json:"..."` and `jsonschema:"description"`
// to document parameters.
func NewFunc[In any](name, description string, fn func(ctx context.Context, in In) (string, error), opts ...Option) runtime.Tool {
	return NewResultFunc(name, description, func(ctx context.Context, in In) (runtime.ToolResult, error) {
		out, err := fn(ctx, in)
		if err != nil {
			return runtime.ToolResult{}, err
		}
		return runtime.ToolResult{Content: out}, nil
	}, opts...)
}

// NewResultFunc creates a strongly-typed runtime.Tool returning a full runtime.ToolResult
// (supporting multimodal Blocks, file Locations, and Meta) with automatic JSON Schema
// generation from In and automatic ToolCallID/Name population.
func NewResultFunc[In any](name, description string, fn func(ctx context.Context, in In) (runtime.ToolResult, error), opts ...Option) runtime.Tool {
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
	if len(cfg.meta) > 0 {
		meta = make(map[string]any, len(cfg.meta))
		maps.Copy(meta, cfg.meta)
	}
	return &typedTool[In]{
		spec: runtime.ToolSpec{
			Name:        name,
			Description: description,
			InputSchema: schemaBytes,
			ReadOnly:    cfg.readOnly,
			Annotations: runtime.ToolAnnotations{
				Destructive: cfg.destructive,
				Concurrency: cfg.concurrency,
			},
			Meta: meta,
		},
		fn: fn,
	}
}

// --- Options ---

type Option func(*funcToolCfg)

// WithReadOnly marks a function tool as safe for concurrent execution and read-only policies.
func WithReadOnly() Option {
	return func(c *funcToolCfg) { c.readOnly = true }
}

// WithDestructive sets ToolSpec.Annotations.Destructive=true so standard
// permission policies require approval and sub-agents reject it structurally.
func WithDestructive() Option {
	return func(c *funcToolCfg) { c.destructive = true }
}

// WithConcurrency overrides how the tool dispatcher schedules this tool relative
// to neighboring tool calls in the same turn (ToolConcurrencyParallel or
// ToolConcurrencyExclusive).
func WithConcurrency(mode runtime.ToolConcurrency) Option {
	return func(c *funcToolCfg) { c.concurrency = mode }
}

// WithMeta merges custom metadata into the tool's ToolSpec.Meta.
func WithMeta(meta map[string]any) Option {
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

// --- Internal Adapter ---

type funcToolCfg struct {
	readOnly    bool
	destructive bool
	concurrency runtime.ToolConcurrency
	meta        map[string]any
}

type typedTool[In any] struct {
	spec runtime.ToolSpec
	fn   func(ctx context.Context, in In) (runtime.ToolResult, error)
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
