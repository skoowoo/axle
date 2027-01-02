package tool

import (
	"context"
	"maps"

	"github.com/skoowoo/axle/runtime"
)

// Registry resolves static tools and dynamic ToolSources for each step,
// deduplicating by tool name so later registrations override earlier ones.
type Registry struct {
	static  []runtime.Tool
	sources []runtime.ToolSource
	filter  func(runtime.ToolSpec) bool
}

// RegistryOption configures a Registry.
type RegistryOption func(*Registry)

// WithFilter excludes tools for which keep(spec) returns false (e.g. stripping
// nested sub-agent or interactive tools inside isolated sub-agents).
func WithFilter(keep func(runtime.ToolSpec) bool) RegistryOption {
	return func(r *Registry) { r.filter = keep }
}

// NewRegistry constructs a Registry from static tools and dynamic ToolSources.
func NewRegistry(static []runtime.Tool, sources []runtime.ToolSource, opts ...RegistryOption) *Registry {
	r := &Registry{
		static:  append([]runtime.Tool(nil), static...),
		sources: append([]runtime.ToolSource(nil), sources...),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// Resolve evaluates static tools followed by dynamic ToolSources, returning
// ordered ToolSpecs and a name-indexed lookup map.
func (r *Registry) Resolve(ctx context.Context, step int) ([]runtime.ToolSpec, map[string]runtime.Tool, error) {
	if r == nil {
		return nil, nil, nil
	}
	info, _ := runtime.RunInfoFromContext(ctx)

	raw := make([]runtime.Tool, 0, len(r.static))
	raw = append(raw, r.static...)
	for _, src := range r.sources {
		if src == nil {
			continue
		}
		var metaCopy map[string]any
		if len(info.Meta) > 0 {
			metaCopy = make(map[string]any, len(info.Meta))
			maps.Copy(metaCopy, info.Meta)
		}
		list, err := src.Tools(ctx, runtime.ToolSourceState{
			Step:      step,
			SessionID: info.SessionID,
			Meta:      metaCopy,
		})
		if err != nil {
			return nil, nil, err
		}
		raw = append(raw, list...)
	}

	index := make(map[string]int, len(raw))
	ordered := make([]runtime.Tool, 0, len(raw))
	for _, t := range raw {
		if t == nil {
			continue
		}
		spec := t.Spec()
		if r.filter != nil && !r.filter(spec) {
			continue
		}
		if idx, exists := index[spec.Name]; exists {
			ordered[idx] = t
			continue
		}
		index[spec.Name] = len(ordered)
		ordered = append(ordered, t)
	}

	specs := make([]runtime.ToolSpec, 0, len(ordered))
	toolMap := make(map[string]runtime.Tool, len(ordered))
	for _, t := range ordered {
		sp := t.Spec()
		specs = append(specs, sp)
		toolMap[sp.Name] = t
	}
	return specs, toolMap, nil
}
