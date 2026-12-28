package runtime

import (
	"context"
	"encoding/json"
)

// ToolAnnotations declares first-class behavioral traits of a Tool so the
// runtime, permission engine, and UI do not rely on tool name heuristics or
// untyped metadata keys.
type ToolAnnotations struct {
	Title       string `json:"title,omitempty"`
	Destructive bool   `json:"destructive,omitempty"`
	Interactive bool   `json:"interactive,omitempty"`
	SubAgent    bool   `json:"subagent,omitempty"`
	Shell       bool   `json:"shell,omitempty"`
}

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	ReadOnly    bool            `json:"readOnly,omitempty"`
	Annotations ToolAnnotations `json:"annotations,omitempty"`
	Meta        map[string]any  `json:"meta,omitempty"`
}

// ResourceOp identifies the kind of filesystem/resource access declared by a tool call.
type ResourceOp string

const (
	ResourceRead  ResourceOp = "read"
	ResourceWrite ResourceOp = "write"
)

// ResourceAccess describes a single resource path touched by a tool invocation.
type ResourceAccess struct {
	Path string     `json:"path"`
	Op   ResourceOp `json:"op"`
}

type Tool interface {
	Spec() ToolSpec
	Execute(ctx context.Context, call ToolCall) (ToolResult, error)
}

// ReadOnlyClassifier is an optional Tool extension that classifies whether a
// specific ToolCall is side-effect-free and safe to run concurrently with other
// read-only calls (for example, a pure read-only bash command).
type ReadOnlyClassifier interface {
	IsReadOnlyCall(ctx context.Context, call ToolCall) bool
}

// ResourceInspector is an optional Tool extension that declares target paths
// touched by a specific ToolCall so permission policies enforce path rules
// without hardcoding tool names or guessing JSON schemas.
type ResourceInspector interface {
	InspectResources(input json.RawMessage) []ResourceAccess
}

// ToolSourceState carries typed per-step runtime context to dynamic ToolSources.
type ToolSourceState struct {
	Step                int
	SessionID           string
	HasSkills           bool
	HasCompactedHistory bool
	Meta                map[string]any // caller-supplied RunInput.Meta (read-only view)
}

// IsSubAgentTool reports whether spec declares a sub-agent delegation tool.
func IsSubAgentTool(spec ToolSpec) bool {
	return spec.Annotations.SubAgent
}

// IsInteractiveTool reports whether spec declares a tool requiring interactive
// user input (such as ask_user) that must not be exposed inside autonomous sub-agents.
func IsInteractiveTool(spec ToolSpec) bool {
	return spec.Annotations.Interactive
}

// IsDestructiveTool reports whether spec declares a destructive or high-impact tool.
func IsDestructiveTool(spec ToolSpec) bool {
	return spec.Annotations.Destructive
}

// IsShellTool reports whether spec declares a shell execution tool (e.g. bash).
func IsShellTool(spec ToolSpec) bool {
	return spec.Annotations.Shell
}

type ToolSource interface {
	Tools(ctx context.Context, state ToolSourceState) ([]Tool, error)
}

type ToolSourceFunc func(ctx context.Context, state ToolSourceState) ([]Tool, error)

func (f ToolSourceFunc) Tools(ctx context.Context, state ToolSourceState) ([]Tool, error) {
	return f(ctx, state)
}

type ToolExecFunc func(ctx context.Context, call ToolCall) (ToolResult, error)

type ToolInterceptor func(next ToolExecFunc) ToolExecFunc

type OutputTruncator interface {
	Truncate(toolName, output string) string
}

type OutputTruncatorFunc func(toolName, output string) string

func (f OutputTruncatorFunc) Truncate(toolName, output string) string { return f(toolName, output) }
