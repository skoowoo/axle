package axle

import (
	"context"
	"errors"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

// Core entry-point type aliases for common Open / Harness / Session usage.
// For advanced customization (custom LLM providers, interceptors, reminders,
// compaction, skills, suspend/resume, fine-grained permission rules, etc.),
// import the focused subpackages directly.
type (
	Agent         = runtime.Agent
	RunInput      = runtime.RunInput
	RunResult     = runtime.RunResult
	ResumeInput   = runtime.ResumeInput
	ContentBlock  = runtime.ContentBlock
	Message       = runtime.Message
	Record        = runtime.Record
	Usage         = runtime.Usage
	Event         = runtime.Event
	EventSink     = runtime.EventSink
	EventSinkFunc = runtime.EventSinkFunc
	PendingAction = runtime.PendingAction

	Extension          = runtime.Extension
	ExtensionRegistrar = runtime.ExtensionRegistrar
	ExtensionFunc      = runtime.ExtensionFunc

	Router         = llmprovider.Router
	RouterConfig   = llmprovider.RouterConfig
	EndpointConfig = llmprovider.EndpointConfig

	PermissionMode  = permission.Mode
	ReasoningEffort = runtime.ReasoningEffort
	StopReason      = runtime.StopReason
	ToolOption      = tool.Option

	TypedResult[T any] = runtime.TypedResult[T]
	TypedOption[T any] = runtime.TypedOption[T]
)

// Built-in permission modes for permission.Rules.Mode and Harness.SetPermissionMode.
const (
	ModeReadOnly   = permission.ModeReadOnly
	ModeSupervised = permission.ModeSupervised
	ModeStandard   = permission.ModeStandard
	ModePermissive = permission.ModePermissive
)

// MaybeRunTrampoline handles internal OS sandbox child trampoline re-exec when
// invoked by agsh (Linux Landlock). Call once at the very start of main().
func MaybeRunTrampoline() {
	agsh.MaybeRunTrampoline()
}

// BuildRouter compiles a pure-Go RouterConfig into a multi-provider *llmprovider.Router.
func BuildRouter(cfg RouterConfig) *Router {
	return llmprovider.BuildRouter(cfg)
}

func TextBlock(text string) ContentBlock { return runtime.TextBlock(text) }

func ImageBase64Block(mimeType, b64 string) ContentBlock {
	return runtime.ImageBase64Block(mimeType, b64)
}

// RunTyped executes one turn on h constrained to the JSON Schema of T.
func RunTyped[T any](ctx context.Context, h *Harness, in RunInput, opts ...TypedOption[T]) (*TypedResult[T], error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	in.SessionID = h.Session(in.SessionID).ID()
	return runtime.RunTyped[T](ctx, h.Agent, in, opts...)
}

func WithTypedRetries[T any](n int) TypedOption[T]    { return runtime.WithTypedRetries[T](n) }
func WithTypedName[T any](name string) TypedOption[T] { return runtime.WithTypedName[T](name) }
func WithTypedValidator[T any](fn func(T) error) TypedOption[T] {
	return runtime.WithTypedValidator[T](fn)
}

// High-frequency custom Go tool constructors for quickstart integrations.
func NewFuncTool[In any](name, description string, fn func(ctx context.Context, in In) (string, error), opts ...ToolOption) runtime.Tool {
	return tool.NewFunc(name, description, fn, opts...)
}

func NewResultTool[In any](name, description string, fn func(ctx context.Context, in In) (runtime.ToolResult, error), opts ...ToolOption) runtime.Tool {
	return tool.NewResultFunc(name, description, fn, opts...)
}

func ToolReadOnly() ToolOption    { return tool.WithReadOnly() }
func ToolDestructive() ToolOption { return tool.WithDestructive() }
func ToolConcurrency(mode runtime.ToolConcurrency) ToolOption {
	return tool.WithConcurrency(mode)
}
