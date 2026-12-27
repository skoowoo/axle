// Package axle is the stable, minimal-import Go SDK for embedding the Axle AI
// Agent Harness into Go applications.
//
// Most host integrations only need to import "github.com/skoowoo/axle".
// Optional capabilities and advanced customization remain cleanly available in
// focused subpackages (mcpclient, skill, session, provider, prompt, workspace,
// permission, runtime).
package axle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

// Provider & multi-model routing types.
type (
	Provider       = runtime.Provider
	Router         = provider.Router
	RouterConfig   = provider.RouterConfig
	EndpointConfig = provider.EndpointConfig
)

// BuildRouter constructs a shared, thread-safe multi-provider Router whose
// credentials can be hot-reloaded via Router.Reload.
func BuildRouter(cfg RouterConfig) *Router {
	return provider.BuildRouter(cfg)
}

// Core agent execution, session, and suspend/resume types.
type (
	Agent              = runtime.Agent
	AgentOption        = runtime.Option
	RunInput           = runtime.RunInput
	RunResult          = runtime.RunResult
	RunInfo            = runtime.RunInfo
	ResumeInput        = runtime.ResumeInput
	PendingAction      = runtime.PendingAction
	SuspendKind        = runtime.SuspendKind
	SessionStore       = runtime.SessionStore
	SkillSource        = runtime.SkillSource
	SkillMeta          = runtime.SkillMeta
	TurnReminder       = runtime.TurnReminder
	TurnReminderFunc   = runtime.TurnReminderFunc
	TurnState          = runtime.TurnState
	StepReminder       = runtime.StepReminder
	StepReminderFunc   = runtime.StepReminderFunc
	StepState          = runtime.StepState
	StopCondition      = runtime.StopCondition
	StopConditionFunc  = runtime.StopConditionFunc
	StopState          = runtime.StopState
	ModelInterceptor   = runtime.ModelInterceptor
	ToolInterceptor    = runtime.ToolInterceptor
	UserRejectionError = runtime.UserRejectionError
)

const (
	SuspendKindApproval = runtime.SuspendKindApproval
	SuspendKindTool     = runtime.SuspendKindTool
)

var (
	ErrSessionSuspended   = runtime.ErrSessionSuspended
	ErrNoPendingAction    = runtime.ErrNoPendingAction
	ErrInvalidResumeToken = runtime.ErrInvalidResumeToken
)

// Suspend pauses an active run from inside a Tool or Approver and persists a
// cross-process resumable checkpoint.
func Suspend(reason string, payload map[string]any) error {
	return runtime.Suspend(reason, payload)
}

// SuspendApprover returns an Approver that suspends the run on Ask decisions
// for external/async approval (IM cards, web consoles, webhooks).
func SuspendApprover() Approver { return runtime.SuspendApprover() }

// DenyApprover returns a fail-closed Approver that rejects every Ask decision.
func DenyApprover() Approver { return runtime.DenyApprover() }

// RunInfoFromContext returns per-invocation RunID, SessionID, and Meta inside
// tools, interceptors, approvers, and context sources.
func RunInfoFromContext(ctx context.Context) (RunInfo, bool) {
	return runtime.RunInfoFromContext(ctx)
}

// Structured output types and helpers.
type (
	ResponseFormat     = runtime.ResponseFormat
	TypedResult[T any] = runtime.TypedResult[T]
	TypedOption[T any] = runtime.TypedOption[T]
)

// RunTyped runs a turn on h and decodes the final answer into T using a JSON
// Schema derived from T, with automatic self-repair retries.
func RunTyped[T any](ctx context.Context, h *Harness, in RunInput, opts ...TypedOption[T]) (*TypedResult[T], error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	return runtime.RunTyped[T](ctx, h.Agent, in, opts...)
}

func WithTypedRetries[T any](n int) TypedOption[T] { return runtime.WithTypedRetries[T](n) }
func WithTypedName[T any](name string) TypedOption[T] {
	return runtime.WithTypedName[T](name)
}
func WithTypedValidator[T any](fn func(T) error) TypedOption[T] {
	return runtime.WithTypedValidator[T](fn)
}

// Content, messages, and reasoning effort.
type (
	Role             = runtime.Role
	BlockType        = runtime.BlockType
	ContentBlock     = runtime.ContentBlock
	Message          = runtime.Message
	Usage            = runtime.Usage
	Location         = runtime.Location
	ReasoningEffort  = runtime.ReasoningEffort
	ImageFileOptions = workspace.ImageFileOptions
)

const (
	RoleUser      = runtime.RoleUser
	RoleAssistant = runtime.RoleAssistant
	RoleTool      = runtime.RoleTool

	BlockText       = runtime.BlockText
	BlockThought    = runtime.BlockThought
	BlockImage      = runtime.BlockImage
	BlockToolCall   = runtime.BlockToolCall
	BlockToolResult = runtime.BlockToolResult

	ReasoningNone    = runtime.ReasoningNone
	ReasoningLow     = runtime.ReasoningLow
	ReasoningMedium  = runtime.ReasoningMedium
	ReasoningHigh    = runtime.ReasoningHigh
	ReasoningMax     = runtime.ReasoningMax
	DefaultReasoning = runtime.DefaultReasoning
)

func ParseReasoningEffort(s string) (ReasoningEffort, bool) {
	return runtime.ParseReasoningEffort(s)
}

func NormalizeReasoningEffort(r ReasoningEffort) ReasoningEffort {
	return runtime.NormalizeReasoningEffort(r)
}

func TextBlock(text string) ContentBlock { return runtime.TextBlock(text) }
func ImageBase64Block(mimeType, b64 string) ContentBlock {
	return runtime.ImageBase64Block(mimeType, b64)
}

// ImageFileBlock reads a local image file and encodes it as an image ContentBlock.
func ImageFileBlock(path string, opts ImageFileOptions) (ContentBlock, error) {
	return workspace.ImageFileBlock(path, opts)
}

// ImageFileBlocks reads multiple local image files into image ContentBlocks.
func ImageFileBlocks(paths []string, opts ImageFileOptions) ([]ContentBlock, error) {
	return workspace.ImageFileBlocks(paths, opts)
}

// Streaming events, normalized stop reasons, and structured error kinds.
type (
	Event         = runtime.Event
	EventType     = runtime.EventType
	EventSink     = runtime.EventSink
	EventSinkFunc = runtime.EventSinkFunc
	ErrorKind     = runtime.ErrorKind
)

const (
	EventRunStart     = runtime.EventRunStart
	EventStepStart    = runtime.EventStepStart
	EventStepEnd      = runtime.EventStepEnd
	EventTextDelta    = runtime.EventTextDelta
	EventThoughtDelta = runtime.EventThoughtDelta
	EventToolStart    = runtime.EventToolStart
	EventToolEnd      = runtime.EventToolEnd
	EventCompactStart = runtime.EventCompactStart
	EventCompactEnd   = runtime.EventCompactEnd
	EventUsage        = runtime.EventUsage
	EventStatus       = runtime.EventStatus
	EventSteer        = runtime.EventSteer
	EventSuspended    = runtime.EventSuspended
	EventSubAgent     = runtime.EventSubAgent
	EventError        = runtime.EventError
	EventRunEnd       = runtime.EventRunEnd

	StopEndTurn     = runtime.StopEndTurn
	StopMaxSteps    = runtime.StopMaxSteps
	StopMaxTokens   = runtime.StopMaxTokens
	StopTokenBudget = runtime.StopTokenBudget
	StopMaxDuration = runtime.StopMaxDuration
	StopDoomLoop    = runtime.StopDoomLoop
	StopRefusal     = runtime.StopRefusal
	StopSuspended   = runtime.StopSuspended
	StopCancelled   = runtime.StopCancelled
	StopError       = runtime.StopError

	ErrKindAuth            = runtime.ErrKindAuth
	ErrKindRateLimit       = runtime.ErrKindRateLimit
	ErrKindContextOverflow = runtime.ErrKindContextOverflow
	ErrKindBadRequest      = runtime.ErrKindBadRequest
	ErrKindServer          = runtime.ErrKindServer
	ErrKindNetwork         = runtime.ErrKindNetwork
	ErrKindUnknown         = runtime.ErrKindUnknown
)

// ClassifyError extracts a stable ErrorKind and retryability flag from err.
func ClassifyError(err error) (ErrorKind, bool) { return runtime.ClassifyError(err) }

// Tool definitions and typed constructors.
type (
	Tool               = runtime.Tool
	ToolSpec           = runtime.ToolSpec
	ToolCall           = runtime.ToolCall
	ToolResult         = runtime.ToolResult
	ToolSource         = runtime.ToolSource
	ReadOnlyClassifier = runtime.ReadOnlyClassifier
	FuncToolOption     = tool.FuncToolOption
	QuestionPrompter   = tool.QuestionPrompter
)

func NewFuncTool[In any](name, description string, fn func(ctx context.Context, in In) (string, error), opts ...FuncToolOption) Tool {
	return tool.NewFuncTool(name, description, fn, opts...)
}

func NewTypedTool[In any](name, description string, fn func(ctx context.Context, in In) (ToolResult, error), opts ...FuncToolOption) Tool {
	return tool.NewTypedTool(name, description, fn, opts...)
}

func FuncToolReadOnly() FuncToolOption                { return tool.FuncToolReadOnly() }
func FuncToolDestructive() FuncToolOption             { return tool.FuncToolDestructive() }
func FuncToolMeta(meta map[string]any) FuncToolOption { return tool.FuncToolMeta(meta) }

// Permissions and approval hooks.
type (
	PermissionMode       = permission.Mode
	PermissionPolicy     = runtime.PermissionPolicy
	PermissionPolicyFunc = runtime.PermissionPolicyFunc
	PermissionDecision   = runtime.PermissionDecision
	PermissionAction     = runtime.PermissionAction
	Approver             = runtime.Approver
	ApproverFunc         = runtime.ApproverFunc
)

const (
	ModeReadOnly   = permission.ModeReadOnly
	ModeSupervised = permission.ModeSupervised
	ModeStandard   = permission.ModeStandard
	ModePermissive = permission.ModePermissive

	PermissionAllow = runtime.PermissionAllow
	PermissionDeny  = runtime.PermissionDeny
	PermissionAsk   = runtime.PermissionAsk
)

func DenyOnAsk(base PermissionPolicy) PermissionPolicy { return permission.DenyOnAsk(base) }

// Common AgentOptions forwarded for Config.AgentOptions.
func WithMaxSteps(n int) AgentOption              { return runtime.WithMaxSteps(n) }
func WithMaxTotalTokens(limit int) AgentOption    { return runtime.WithMaxTotalTokens(limit) }
func WithMaxToolConcurrency(n int) AgentOption    { return runtime.WithMaxToolConcurrency(n) }
func WithDoomLoopLimit(n int) AgentOption         { return runtime.WithDoomLoopLimit(n) }
func WithToolTimeout(d time.Duration) AgentOption { return runtime.WithToolTimeout(d) }
func WithTurnReminders(r ...TurnReminder) AgentOption {
	return runtime.WithTurnReminders(r...)
}
func WithStepReminders(r ...StepReminder) AgentOption {
	return runtime.WithStepReminders(r...)
}
func WithStopConditions(conds ...StopCondition) AgentOption {
	return runtime.WithStopConditions(conds...)
}
func WithToolInterceptors(ti ...ToolInterceptor) AgentOption {
	return runtime.WithToolInterceptors(ti...)
}
func WithModelInterceptors(mi ...ModelInterceptor) AgentOption {
	return runtime.WithModelInterceptors(mi...)
}
func MaxDuration(limit time.Duration) StopCondition { return runtime.MaxDuration(limit) }

// WorkspaceConfig holds optional advanced workspace and sandbox overrides.
// Most callers only need Config.Cwd (or leave Cwd empty for an isolated temp workspace).
type WorkspaceConfig struct {
	ExtraWritableDirs     []string
	ReadOnlyDirs          []string
	FS                    workspace.FS
	WrapFS                func(workspace.FS) workspace.FS
	Exec                  workspace.Exec
	Shell                 *workspace.AgshConfig
	ProjectContext        runtime.ProjectContextSource
	DisableProjectContext bool
}

// Config is the host-facing assembly input for one Agent.
// Optional capabilities such as MCP servers attach via Open(..., mcpclient.WithServers(...)).
type Config struct {
	// Model & Provider
	Model     string          // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	Provider  Provider        // custom Provider or shared *axle.Router (takes precedence over Router)
	Router    RouterConfig    // built-in multi-provider config (call .WithEnv() to read env vars)
	Reasoning ReasoningEffort // reasoning depth: ReasoningNone | ReasoningLow | ReasoningMedium (default) | ReasoningHigh | ReasoningMax

	// Instructions & Capabilities
	Instructions string        // replaces prompt.DefaultBaseInstructions when non-empty
	Tools        []Tool        // custom Go tools via axle.NewFuncTool / NewTypedTool (same name overrides built-ins)
	Skills       []SkillSource // lazy-loaded Agent Skills (e.g. skill.NewDirSource, skill.NewFSSource, skill.NewStaticSource)

	// Workspace
	//   - Cwd set: mounts Cwd with built-in workspace tools and agsh sandbox (kept on Close).
	//   - Cwd empty (default): creates an isolated temporary workspace cleaned up on Close().
	//   - DisableWorkspace: true: disables workspace tools, agsh, and temp directory creation.
	Cwd              string
	DisableWorkspace bool
	Workspace        *WorkspaceConfig // advanced FS/Exec/agsh overrides (start from permission.FileConfig for custom shell rules)

	// Session, Permission & Interaction
	SessionDir       string           // on-disk JSONL session directory (ignored when SessionStore is set)
	SessionStore     SessionStore     // custom store or shared *session.JSONLStore (defaults to in-memory)
	PermissionMode   PermissionMode   // restriction level: ModeReadOnly | ModeSupervised | ModeStandard (default) | ModePermissive
	PermissionPolicy PermissionPolicy // takes precedence over PermissionMode and Workspace.Shell
	Approver         Approver         // nil fails closed on Ask; use ApproverFunc, SuspendApprover(), or DenyApprover()
	QuestionPrompter QuestionPrompter // when set, enables the built-in ask_user tool
	Sink             EventSink

	// AgentOptions are appended after Open's defaults, allowing callers to override or extend
	// any low-level AgentOption (e.g. WithTurnReminders, WithStepReminders, WithCompactor,
	// WithStopConditions, WithToolInterceptors) without abandoning axle.Open.
	AgentOptions []AgentOption
}

// OpenContext exposes controlled extension hooks to Option plugins
// (such as mcpclient.WithServers) during Open without coupling axle to
// optional capability packages.
type OpenContext struct {
	cwd          string
	sink         EventSink
	toolSources  []ToolSource
	agentOptions []AgentOption
	closers      []func() error
}

// Cwd returns the active workspace directory (empty when DisableWorkspace is true).
func (oc *OpenContext) Cwd() string { return oc.cwd }

// Sink returns the Harness-level EventSink configured on Config, if any.
func (oc *OpenContext) Sink() EventSink { return oc.sink }

// AddToolSources registers dynamic ToolSources on the Agent (also marking the
// harness as having active tools for permission prompt hints).
func (oc *OpenContext) AddToolSources(sources ...ToolSource) {
	for _, s := range sources {
		if s != nil {
			oc.toolSources = append(oc.toolSources, s)
		}
	}
}

// AddAgentOptions appends AgentOptions before Config.AgentOptions.
func (oc *OpenContext) AddAgentOptions(opts ...AgentOption) {
	for _, o := range opts {
		if o != nil {
			oc.agentOptions = append(oc.agentOptions, o)
		}
	}
}

// OnClose registers a cleanup callback invoked automatically on Harness.Close()
// (and on Open failure rollback) in LIFO order.
func (oc *OpenContext) OnClose(fn func() error) {
	if fn != nil {
		oc.closers = append(oc.closers, fn)
	}
}

// Option extends Open with optional capabilities (e.g. mcpclient.WithServers)
// whose resources are cleaned up automatically on Harness.Close().
type Option func(context.Context, *OpenContext) error

// Harness is an assembled Agent plus the resources Open created.
type Harness struct {
	Agent         *Agent
	Router        *Router
	Store         SessionStore
	agsh          *workspace.AgshExec
	cwd           string
	delegateShell bool
	close         func() error
}

// Cwd returns the active workspace directory (empty when DisableWorkspace is true).
func (h *Harness) Cwd() string {
	if h == nil {
		return ""
	}
	return h.cwd
}

// Run executes one agent turn, delegating directly to h.Agent.Run.
func (h *Harness) Run(ctx context.Context, in RunInput) (*RunResult, error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	return h.Agent.Run(ctx, in)
}

// RunText is a convenience wrapper for running a single text prompt on sessionID.
func (h *Harness) RunText(ctx context.Context, sessionID, text string) (*RunResult, error) {
	return h.Run(ctx, RunInput{
		SessionID: sessionID,
		Blocks:    []ContentBlock{TextBlock(text)},
	})
}

// Resume continues a suspended session from its persisted checkpoint,
// delegating directly to h.Agent.Resume.
func (h *Harness) Resume(ctx context.Context, in ResumeInput) (*RunResult, error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	return h.Agent.Resume(ctx, in)
}

// SetPermissionMode updates the active restriction level (readonly / supervised /
// standard / permissive) across both the Agent's PermissionPolicy and the backing
// agsh engine + OS sandbox network posture (preserving custom rules, session
// approvals, and PathGuard boundaries).
func (h *Harness) SetPermissionMode(mode PermissionMode) error {
	if h == nil || h.Agent == nil {
		return nil
	}
	parsed, ok := permission.ParseMode(string(mode))
	if !ok {
		return fmt.Errorf("unknown permission mode: %q (want readonly|supervised|standard|permissive)", mode)
	}
	if h.agsh != nil {
		if h.delegateShell {
			if err := h.agsh.ApplyMode(parsed); err != nil {
				return err
			}
			h.Agent.SetPermissionPolicy(permission.NewAgshPolicy(h.agsh.Policy(), h.cwd))
			return nil
		}
		if parsed == permission.ModeReadOnly {
			_ = h.agsh.ApplyMode(permission.ModeReadOnly)
		} else {
			_ = h.agsh.ApplyMode(permission.ModePermissive)
		}
	}
	h.Agent.SetPermissionPolicy(permission.NewModePolicy(parsed))
	return nil
}

// AgshEngine returns the live mutable *agsh.DefaultEngine backing this Harness
// (nil when workspace/bash is disabled or a custom Exec is injected).
func (h *Harness) AgshEngine() *agsh.DefaultEngine {
	if h == nil || h.agsh == nil {
		return nil
	}
	return h.agsh.Engine()
}

// Close releases registered Option resources (such as MCP connections), shell
// resources, and any temporary workspace created by Open. It is safe to call
// multiple times.
func (h *Harness) Close() error {
	if h == nil || h.close == nil {
		return nil
	}
	fn := h.close
	h.close = nil
	return fn()
}

// Open builds an Agent from host-supplied config and optional capability plugins
// (such as mcpclient.WithServers). It does not read ~/.config/axle or scan home
// skill directories, and performs no network model-list requests during startup.
func Open(ctx context.Context, cfg Config, openOpts ...Option) (*Harness, error) {
	ws := WorkspaceConfig{}
	if cfg.Workspace != nil {
		ws = *cfg.Workspace
	}

	var ephemeralCwd string
	cwd := strings.TrimSpace(cfg.Cwd)
	if !cfg.DisableWorkspace && cwd == "" {
		tmp, err := os.MkdirTemp("", "axle-ws-*")
		if err != nil {
			return nil, fmt.Errorf("axle temp workspace: %w", err)
		}
		cwd = tmp
		ephemeralCwd = tmp
	}

	cleanupOnErr := func(closers []func() error, closeShell func() error) {
		for i := len(closers) - 1; i >= 0; i-- {
			_ = closers[i]()
		}
		if closeShell != nil {
			_ = closeShell()
		}
		if ephemeralCwd != "" {
			_ = os.RemoveAll(ephemeralCwd)
		}
	}

	prov := cfg.Provider
	var router *provider.Router
	if prov == nil {
		router = provider.BuildRouter(cfg.Router)
		prov = router
	} else if r, ok := cfg.Provider.(*provider.Router); ok {
		router = r
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" || model == "default" {
		model = strings.TrimSpace(cfg.Router.DefaultModel)
	}
	if model == "" || model == "default" {
		model = cfg.Router.InferDefaultModel()
	}
	if (model == "" || model == "default") && router != nil {
		model = router.DefaultModel()
	}
	contextWindow := 200_000
	if router != nil && model != "" {
		// Static preset lookup (zero network latency on startup).
		if info, ok := router.LookupPresetModel(model); ok && info.ContextWindow > 0 {
			contextWindow = info.ContextWindow
		}
	}

	store := cfg.SessionStore
	if store == nil && strings.TrimSpace(cfg.SessionDir) != "" {
		jsonl, err := session.NewJSONLStore(cfg.SessionDir)
		if err != nil {
			cleanupOnErr(nil, nil)
			return nil, fmt.Errorf("axle session store: %w", err)
		}
		store = jsonl
	}
	if store == nil {
		store = session.NewMemoryStore()
	}

	var skills []runtime.SkillSource
	for _, s := range cfg.Skills {
		if s != nil {
			skills = append(skills, s)
		}
	}

	// Delegate shell policy and post-expansion approval directly to agsh whenever
	// we own the built-in agsh executor and are not running under asynchronous
	// SuspendApprover or a custom PermissionPolicy.
	delegateShellToAgsh := !cfg.DisableWorkspace &&
		ws.Exec == nil && cfg.PermissionPolicy == nil &&
		!runtime.IsSuspendApprover(cfg.Approver)

	// Validate PermissionMode up front when explicitly supplied.
	effectiveLevel := permission.ModeStandard
	if cfg.PermissionMode != "" {
		parsed, ok := permission.ParseMode(string(cfg.PermissionMode))
		if !ok {
			cleanupOnErr(nil, nil)
			return nil, fmt.Errorf("axle: unknown permission mode %q (want readonly|supervised|standard|permissive)", cfg.PermissionMode)
		}
		effectiveLevel = parsed
	}

	effectiveReasoning := runtime.DefaultReasoning
	if cfg.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(string(cfg.Reasoning))
		if !ok {
			cleanupOnErr(nil, nil)
			return nil, fmt.Errorf("axle: unknown reasoning effort %q (want none|low|medium|high|max)", cfg.Reasoning)
		}
		effectiveReasoning = parsed
	}

	// Resolve declarative agsh.FileConfig in precedence order:
	//   Workspace.Shell.FileConfig > PermissionMode preset (defaults to standard 8/10 baseline).
	var effectiveShellFC *agsh.FileConfig
	if ws.Shell != nil && ws.Shell.FileConfig != nil {
		effectiveShellFC = ws.Shell.FileConfig
	} else if !cfg.DisableWorkspace && (ws.Shell == nil || (!ws.Shell.ModeSet && !ws.Shell.ReadOnly)) {
		preset, _ := permission.FileConfig(effectiveLevel)
		if !delegateShellToAgsh {
			// When axle's tool-level PermissionPolicy or SuspendApprover gates bash
			// pre-flight, keep agsh's red-line denies, PathGuard, and OS sandbox active
			// without double-prompting inside agsh (mirroring readonly for defense in depth).
			if effectiveLevel != permission.ModeReadOnly || cfg.PermissionPolicy != nil {
				preset.Mode = "bypass"
				preset.Command.Ask = nil
				preset.Command.AskCategories = nil
			}
		}
		effectiveShellFC = &preset
	}

	rwDirs := append([]string(nil), ws.ExtraWritableDirs...)
	var roDirs []string
	var tools []runtime.Tool
	var closeShell func() error
	var agExecRef *workspace.AgshExec

	if !cfg.DisableWorkspace {
		roDirs = append([]string(nil), ws.ReadOnlyDirs...)
		for _, src := range skills {
			roDirs = append(roDirs, skillDirsFromSource(ctx, src)...)
		}

		bashExec := ws.Exec
		if bashExec == nil {
			agCfg := buildAgshConfig(cfg, ws, effectiveShellFC, cwd, roDirs, rwDirs, delegateShellToAgsh)
			agExec, err := workspace.NewAgshExec(agCfg)
			if err != nil {
				cleanupOnErr(nil, nil)
				return nil, fmt.Errorf("axle agsh: %w", err)
			}
			closeShell = agExec.Close
			agExecRef = agExec
			bashExec = agExec
		}

		var fs workspace.FS = ws.FS
		if fs == nil {
			localFS := workspace.NewLocalFS(cwd, rwDirs...)
			if len(roDirs) > 0 {
				localFS.WithReadOnlyDirs(roDirs...)
			}
			if agExecRef != nil && agExecRef.ArtifactDir() != "" {
				localFS.WithReadOnlyDirs(agExecRef.ArtifactDir())
			}
			// Bind LocalFS to the same agsh.PathGuard so path rules apply identically to file tools and bash.
			if agExecRef != nil && agExecRef.PathGuard() != nil {
				localFS.WithPathGuard(agExecRef.PathGuard())
			}
			fs = localFS
		}
		if ws.WrapFS != nil {
			fs = ws.WrapFS(fs)
		}

		tools = tool.DefaultBuiltins(fs, bashExec)
	}
	if cfg.QuestionPrompter != nil {
		tools = append(tools, tool.NewAskUserTool(cfg.QuestionPrompter))
	}
	if len(cfg.Tools) > 0 {
		tools = append(tools, cfg.Tools...)
	}

	opts := []runtime.Option{
		runtime.WithProvider(prov),
		runtime.WithModel(model),
		runtime.WithContextWindow(contextWindow),
		runtime.WithReasoning(effectiveReasoning),
		runtime.WithCwd(cwd),
		runtime.WithExtraWritableDirs(rwDirs...),
		runtime.WithPromptComposer(prompt.NewComposer()),
		runtime.WithTools(tools...),
		runtime.WithCompactTrigger(session.ThresholdTrigger(0.80)),
		runtime.WithCompactor(&session.SummaryCompactor{Provider: prov}),
		runtime.WithSessionStore(store),
		runtime.WithToolSources(session.NewRecallToolSource(store)),
	}
	if strings.TrimSpace(cfg.Instructions) != "" {
		opts = append(opts, runtime.WithInstructions(cfg.Instructions))
	} else {
		opts = append(opts, runtime.WithInstructions(prompt.DefaultBaseInstructions))
	}
	if ws.DisableProjectContext {
		opts = append(opts, runtime.WithProjectContext(nil))
	} else if ws.ProjectContext != nil {
		opts = append(opts, runtime.WithProjectContext(ws.ProjectContext))
	} else if !cfg.DisableWorkspace && ephemeralCwd == "" && cwd != "" {
		opts = append(opts, runtime.WithProjectContext(workspace.ProjectContextSource()))
	}

	openCtx := &OpenContext{
		cwd:  cwd,
		sink: cfg.Sink,
	}
	for _, opt := range openOpts {
		if opt == nil {
			continue
		}
		if err := opt(ctx, openCtx); err != nil {
			cleanupOnErr(openCtx.closers, closeShell)
			return nil, err
		}
	}

	if cfg.PermissionPolicy != nil {
		opts = append(opts, runtime.WithPermissionPolicy(cfg.PermissionPolicy))
	} else if delegateShellToAgsh && agExecRef != nil {
		opts = append(opts, runtime.WithPermissionPolicy(permission.NewAgshPolicy(agExecRef.Policy(), cwd)))
	} else {
		opts = append(opts, runtime.WithPermissionPolicy(permission.NewModePolicy(effectiveLevel)))
	}

	if len(skills) > 0 {
		opts = append(opts,
			runtime.WithSkillSources(skills...),
			runtime.WithToolSources(skill.NewToolSource(skills...)),
		)
	}
	if cfg.Approver != nil {
		opts = append(opts, runtime.WithApprover(cfg.Approver))
	}
	if cfg.Sink != nil {
		opts = append(opts, runtime.WithEventSinks(cfg.Sink))
	}
	if len(openCtx.toolSources) > 0 {
		opts = append(opts, runtime.WithToolSources(openCtx.toolSources...))
	}
	if len(openCtx.agentOptions) > 0 {
		opts = append(opts, openCtx.agentOptions...)
	}
	if len(cfg.AgentOptions) > 0 {
		opts = append(opts, cfg.AgentOptions...)
	}

	ag, err := runtime.New(opts...)
	if err != nil {
		cleanupOnErr(openCtx.closers, closeShell)
		return nil, err
	}

	closers := openCtx.closers
	return &Harness{
		Agent:         ag,
		Router:        router,
		Store:         store,
		agsh:          agExecRef,
		cwd:           cwd,
		delegateShell: delegateShellToAgsh,
		close: func() error {
			var errs []error
			for i := len(closers) - 1; i >= 0; i-- {
				if err := closers[i](); err != nil {
					errs = append(errs, err)
				}
			}
			if closeShell != nil {
				if err := closeShell(); err != nil {
					errs = append(errs, err)
				}
			}
			if ephemeralCwd != "" {
				if err := os.RemoveAll(ephemeralCwd); err != nil {
					errs = append(errs, err)
				}
			}
			return errors.Join(errs...)
		},
	}, nil
}

func buildAgshConfig(
	cfg Config,
	ws WorkspaceConfig,
	effectiveShellFC *agsh.FileConfig,
	cwd string,
	roDirs []string,
	rwDirs []string,
	delegateShellToAgsh bool,
) workspace.AgshConfig {
	var agCfg workspace.AgshConfig
	if ws.Shell != nil {
		agCfg = *ws.Shell
	}
	agCfg.Stateful = true
	if agCfg.FileConfig == nil && effectiveShellFC != nil {
		agCfg.FileConfig = effectiveShellFC
	}
	if strings.TrimSpace(agCfg.DefaultCwd) == "" {
		agCfg.DefaultCwd = cwd
	}
	if len(roDirs) > 0 {
		agCfg.ExtraReadableDirs = append(append([]string(nil), agCfg.ExtraReadableDirs...), roDirs...)
	}
	if len(agCfg.ExtraWritableDirs) == 0 && len(rwDirs) > 0 {
		agCfg.ExtraWritableDirs = rwDirs
	}

	if agCfg.FileConfig == nil && !agCfg.ModeSet && !agCfg.ReadOnly {
		agCfg.ModeSet = true
		if delegateShellToAgsh {
			switch cfg.PermissionMode {
			case permission.ModeReadOnly:
				agCfg.Mode = agsh.ModeReadOnly
			case permission.ModeSupervised:
				agCfg.Mode = agsh.ModeAsk
			default:
				agCfg.Mode = agsh.ModeBypass
			}
		} else {
			// When axle's tool-level policy/SuspendApprover has already gated the
			// bash tool call, keep agsh's PathGuard + OS sandbox enforcing while
			// mirroring ModeReadOnly for defense in depth.
			if cfg.PermissionMode == permission.ModeReadOnly && cfg.PermissionPolicy == nil {
				agCfg.Mode = agsh.ModeReadOnly
			} else {
				agCfg.Mode = agsh.ModeBypass
			}
		}
	}

	if delegateShellToAgsh && agCfg.Approver == nil {
		agCfg.Approver = workspace.BridgeAgshApprover(cfg.Approver)
	}
	return agCfg
}

func skillDirsFromSource(ctx context.Context, src runtime.SkillSource) []string {
	list, err := src.List(ctx)
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var dirs []string
	for _, sk := range list {
		path := strings.TrimSpace(sk.Path)
		if path == "" {
			continue
		}
		dir := filepath.Dir(path)
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	return dirs
}

const (
	// DefaultSubAgentMaxSteps caps sub-agent reasoning loops more tightly than the main agent.
	DefaultSubAgentMaxSteps = 16

	// DefaultSubAgentInstructions guides autonomous sub-agents to work independently
	// inside their isolated temporary workspace and return concise findings.
	DefaultSubAgentInstructions = "You are an autonomous sub-agent executing a focused, non-interactive subtask.\n" +
		"- Work independently without asking the user questions or requesting approval.\n" +
		"- Your workspace is an isolated temporary directory that is discarded when you finish; any attached reference paths are read-only.\n" +
		"- Return only a clear, concise final result for the parent agent."
)

// SubAgentConfig configures an autonomous, isolated sub-agent exposed as a runtime.Tool.
//
// Sub-agents are positioned for non-main-flow, harmless or low-harm delegated work:
//   - Zero interactive approval: Ask verdicts fail closed (Deny); ask_user and suspend are disabled.
//   - No nesting: sub-agents are structurally forbidden from invoking other sub-agents.
//   - Isolated ephemeral workspace: each invocation gets a fresh temporary directory cleaned up
//     automatically on return, with optional read-only host paths mounted and optional host
//     files/directories or in-memory files seeded inside.
//   - Automatic observability & accounting: child events forward to the parent's EventSink as
//     runtime.EventSubAgent, and token usage rolls up into the parent's TotalUsage and MaxTotalTokens.
type SubAgentConfig struct {
	Name        string // tool name exposed to parent (default: "subagent")
	Description string // tool description shown to parent model

	// Model & Provider
	Model     string          // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	Provider  Provider        // custom Provider or shared *Router (takes precedence over Router)
	Router    RouterConfig    // built-in multi-provider configuration
	Reasoning ReasoningEffort // reasoning depth: ReasoningNone | ReasoningLow | ReasoningMedium (default) | ReasoningHigh | ReasoningMax

	// Instructions & Capabilities
	Instructions string        // replaces DefaultSubAgentInstructions when non-empty
	Tools        []Tool        // extra tools (sub-agent and interactive tools are stripped structurally)
	Skills       []SkillSource // lazy-loaded Agent Skills

	// Ephemeral Workspace (fresh temp dir per invocation, cleaned up automatically on return)
	//   - DisableWorkspace: true disables workspace tools, bash, and temp dir creation.
	//   - ReadOnlyPaths: host directories or files mounted read-only (zero copy, cannot be modified).
	//   - CopyPaths: host directories or files copied into each invocation's temp workspace.
	//   - Files: in-memory files (relative path -> content) seeded into each invocation's temp workspace.
	DisableWorkspace bool
	ReadOnlyPaths    []string
	CopyPaths        []string
	Files            map[string][]byte

	// Guardrails (tighter defaults than the main agent; zero interactive approval)
	MaxSteps       int           // default: DefaultSubAgentMaxSteps (16)
	MaxTotalTokens int           // optional per-invocation token cap (in addition to parent's MaxTotalTokens)
	MaxDuration    time.Duration // optional per-invocation wall-clock cap
	Network        string        // "" (default: "none") | "localhost" | "all"

	AgentOptions []AgentOption
}

// SubAgentTool is an autonomous, workspace-isolated sub-agent implementing runtime.Tool.
// Callers may attach additional read-only paths, copied host paths, or seeded in-memory
// files at any time via AddReadOnlyPaths, AddCopyPaths, and AddFile.
type SubAgentTool struct {
	cfg           SubAgentConfig
	spec          runtime.ToolSpec
	prov          runtime.Provider
	model         string
	contextWindow int
	network       string
	skills        []runtime.SkillSource
	extraTools    []runtime.Tool

	mu        sync.RWMutex
	roPaths   []string
	copyPaths []string
	files     map[string][]byte
}

// NewSubAgentTool validates cfg and returns an autonomous sub-agent tool ready to pass
// into Config.Tools or runtime.WithTools.
func NewSubAgentTool(cfg SubAgentConfig) (*SubAgentTool, error) {
	prov := cfg.Provider
	var router *provider.Router
	if prov == nil {
		router = provider.BuildRouter(cfg.Router)
		prov = router
	} else if r, ok := cfg.Provider.(*provider.Router); ok {
		router = r
	}
	if prov == nil {
		return nil, errors.New("axle: subagent provider is required")
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" || model == "default" {
		model = strings.TrimSpace(cfg.Router.DefaultModel)
	}
	if model == "" || model == "default" {
		model = cfg.Router.InferDefaultModel()
	}
	if (model == "" || model == "default") && router != nil {
		model = router.DefaultModel()
	}
	contextWindow := 200_000
	if router != nil && model != "" {
		if info, ok := router.LookupPresetModel(model); ok && info.ContextWindow > 0 {
			contextWindow = info.ContextWindow
		}
	}

	netMode := strings.TrimSpace(cfg.Network)
	if netMode != "" {
		if _, ok := agsh.ParseNetworkMode(netMode); !ok {
			return nil, fmt.Errorf("axle: invalid subagent network mode %q", cfg.Network)
		}
	}

	reasoning := runtime.DefaultReasoning
	if cfg.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(string(cfg.Reasoning))
		if !ok {
			return nil, fmt.Errorf("axle: invalid subagent reasoning effort %q (want none|low|medium|high|max)", cfg.Reasoning)
		}
		reasoning = parsed
	}
	cfg.Reasoning = reasoning

	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "subagent"
	}
	desc := strings.TrimSpace(cfg.Description)
	if desc == "" {
		desc = "Delegate a focused, low-harm subtask to an isolated autonomous sub-agent and return only its concise final result."
	}

	var skills []runtime.SkillSource
	for _, s := range cfg.Skills {
		if s != nil {
			skills = append(skills, s)
		}
	}

	// Filter out nested sub-agents and interactive tools upfront (runtime also enforces structurally).
	var extraTools []runtime.Tool
	readOnly := true
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		sp := t.Spec()
		if runtime.IsSubAgentTool(sp) || runtime.IsInteractiveTool(sp) {
			continue
		}
		if !sp.ReadOnly {
			readOnly = false
		}
		extraTools = append(extraTools, t)
	}

	st := &SubAgentTool{
		cfg:           cfg,
		prov:          prov,
		model:         model,
		contextWindow: contextWindow,
		network:       netMode,
		skills:        skills,
		extraTools:    extraTools,
		files:         map[string][]byte{},
		spec: runtime.ToolSpec{
			Name:        name,
			Description: desc,
			ReadOnly:    readOnly,
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"task": {"type": "string", "description": "Clear, self-contained task description for the sub-agent"},
					"context": {"type": "string", "description": "Optional background context or constraints"}
				},
				"required": ["task"]
			}`),
			Meta: map[string]any{runtime.MetaKeySubAgent: true},
		},
	}

	if err := st.AddReadOnlyPaths(cfg.ReadOnlyPaths...); err != nil {
		return nil, err
	}
	if err := st.AddCopyPaths(cfg.CopyPaths...); err != nil {
		return nil, err
	}
	for rel, data := range cfg.Files {
		if err := st.AddFile(rel, data); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (t *SubAgentTool) Spec() ToolSpec { return t.spec }

// AddReadOnlyPaths mounts additional host directories or files read-only into
// future invocations of this sub-agent (zero copy; writes are denied).
func (t *SubAgentTool) AddReadOnlyPaths(paths ...string) error {
	var normalized []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := normalizeHostPath(p)
		if err != nil {
			return fmt.Errorf("axle: subagent read-only path %q: %w", p, err)
		}
		normalized = append(normalized, abs)
	}
	if len(normalized) == 0 {
		return nil
	}
	t.mu.Lock()
	for _, abs := range normalized {
		if !slices.Contains(t.roPaths, abs) {
			t.roPaths = append(t.roPaths, abs)
		}
	}
	t.mu.Unlock()
	return nil
}

// AddCopyPaths schedules additional host directories or files to be copied into
// each invocation's ephemeral temporary workspace.
func (t *SubAgentTool) AddCopyPaths(paths ...string) error {
	var normalized []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := normalizeHostPath(p)
		if err != nil {
			return fmt.Errorf("axle: subagent copy path %q: %w", p, err)
		}
		normalized = append(normalized, abs)
	}
	if len(normalized) == 0 {
		return nil
	}
	t.mu.Lock()
	for _, abs := range normalized {
		if !slices.Contains(t.copyPaths, abs) {
			t.copyPaths = append(t.copyPaths, abs)
		}
	}
	t.mu.Unlock()
	return nil
}

// AddFile seeds an in-memory file at relPath inside each invocation's ephemeral
// temporary workspace. relPath must be a clean relative path that does not escape the workspace.
func (t *SubAgentTool) AddFile(relPath string, data []byte) error {
	clean, err := validateSubAgentRelPath(relPath)
	if err != nil {
		return fmt.Errorf("axle: subagent file %q: %w", relPath, err)
	}
	cp := append([]byte(nil), data...)
	t.mu.Lock()
	t.files[clean] = cp
	t.mu.Unlock()
	return nil
}

func (t *SubAgentTool) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	if runtime.InSubAgent(ctx) {
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       t.spec.Name,
			Content:    "nested sub-agents are not allowed",
			IsError:    true,
		}, nil
	}

	// Validate arguments before creating any temporary workspace on disk.
	var in struct {
		Task string `json:"task"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if strings.TrimSpace(in.Task) == "" {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "task is required", IsError: true}, nil
	}

	t.mu.RLock()
	roPaths := append([]string(nil), t.roPaths...)
	copyPaths := append([]string(nil), t.copyPaths...)
	files := make(map[string][]byte, len(t.files))
	for k, v := range t.files {
		files[k] = append([]byte(nil), v...)
	}
	t.mu.RUnlock()

	var tmpDir string
	var closeShell func() error
	defer func() {
		if closeShell != nil {
			_ = closeShell()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	var tools []runtime.Tool
	var copiedNames []string
	var seededNames []string
	var policy runtime.PermissionPolicy

	if !t.cfg.DisableWorkspace {
		dir, err := os.MkdirTemp("", "axle-sub-*")
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "create temp workspace: " + err.Error(), IsError: true}, nil
		}
		if resolved, rerr := filepath.EvalSymlinks(dir); rerr == nil {
			dir = filepath.Clean(resolved)
		}
		tmpDir = dir

		copiedNames, err = populateSubAgentCopies(tmpDir, copyPaths)
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "populate workspace copies: " + err.Error(), IsError: true}, nil
		}
		seededNames, err = populateSubAgentFiles(tmpDir, files)
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "populate workspace files: " + err.Error(), IsError: true}, nil
		}

		effectiveRO := append([]string(nil), roPaths...)
		for _, src := range t.skills {
			effectiveRO = append(effectiveRO, skillDirsFromSource(ctx, src)...)
		}

		subFC := workspace.SubAgentAgshFileConfig(effectiveRO...)
		if t.network != "" {
			subFC.Sandbox.Network = t.network
		}

		agExec, err := workspace.NewAgshExec(workspace.AgshConfig{
			FileConfig: &subFC,
			DefaultCwd: tmpDir,
			Stateful:   true,
		})
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent shell: " + err.Error(), IsError: true}, nil
		}
		closeShell = agExec.Close
		bashExec := agExec
		polEng := agExec.Policy()
		pathGuard := agExec.PathGuard()

		localFS := workspace.NewLocalFS(tmpDir)
		if len(effectiveRO) > 0 {
			localFS.WithReadOnlyDirs(effectiveRO...)
		}
		if agExec.ArtifactDir() != "" {
			localFS.WithReadOnlyDirs(agExec.ArtifactDir())
		}
		if pathGuard != nil {
			localFS.WithPathGuard(pathGuard)
		}

		tools = tool.DefaultBuiltins(localFS, bashExec)
		policy = subAgentPolicy(permission.DenyOnAsk(permission.NewAgshPolicy(polEng, tmpDir)))
	} else {
		policy = subAgentPolicy(runtime.PermissionPolicyFunc(func(_ context.Context, _ runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}))
	}

	if len(t.extraTools) > 0 {
		tools = append(tools, t.extraTools...)
	}

	instructions := strings.TrimSpace(t.cfg.Instructions)
	if instructions == "" {
		instructions = DefaultSubAgentInstructions
	}
	if wsNote := formatSubAgentWorkspaceNote(tmpDir, copiedNames, seededNames, roPaths); wsNote != "" {
		instructions += "\n\n" + wsNote
	}

	maxSteps := t.cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultSubAgentMaxSteps
	}

	opts := []runtime.Option{
		runtime.WithProvider(t.prov),
		runtime.WithModel(t.model),
		runtime.WithContextWindow(t.contextWindow),
		runtime.WithReasoning(t.cfg.Reasoning),
		runtime.WithCwd(tmpDir),
		runtime.WithPromptComposer(prompt.NewComposer()),
		runtime.WithInstructions(instructions),
		runtime.WithProjectContext(nil),
		runtime.WithTools(tools...),
		runtime.WithPermissionPolicy(policy),
		runtime.WithMaxSteps(maxSteps),
		runtime.WithSessionStore(session.NewMemoryStore()),
	}
	if t.cfg.MaxTotalTokens > 0 {
		opts = append(opts, runtime.WithMaxTotalTokens(t.cfg.MaxTotalTokens))
	}
	if t.cfg.MaxDuration > 0 {
		opts = append(opts, runtime.WithStopConditions(runtime.MaxDuration(t.cfg.MaxDuration)))
	}
	if len(t.skills) > 0 {
		opts = append(opts,
			runtime.WithSkillSources(t.skills...),
			runtime.WithToolSources(skill.NewToolSource(t.skills...)),
		)
	}
	if len(t.cfg.AgentOptions) > 0 {
		opts = append(opts, t.cfg.AgentOptions...)
	}

	ag, err := runtime.New(opts...)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent: " + err.Error(), IsError: true}, nil
	}

	delegate, err := tool.NewSubAgentTool(t.spec.Name, t.spec.Description, ag, t.spec.ReadOnly)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: err.Error(), IsError: true}, nil
	}
	return delegate.Execute(ctx, call)
}

func subAgentPolicy(base runtime.PermissionPolicy) runtime.PermissionPolicy {
	return permission.DenyOnAsk(runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if runtime.IsSubAgentTool(spec) {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "nested sub-agents are not allowed"}, nil
		}
		if runtime.IsInteractiveTool(spec) {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "interactive tools are disabled inside sub-agents"}, nil
		}
		if spec.Meta != nil {
			if destructive, _ := spec.Meta["destructiveHint"].(bool); destructive {
				return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "destructive tool is forbidden inside sub-agents: " + call.Name}, nil
			}
		}
		return base.Evaluate(ctx, call, spec)
	}))
}

func formatSubAgentWorkspaceNote(tmpDir string, copiedNames, seededNames, roPaths []string) string {
	if tmpDir == "" && len(roPaths) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<subagent-workspace>\n")
	if tmpDir != "" {
		sb.WriteString("Temporary scratch workspace (writable, discarded after this task): ")
		sb.WriteString(tmpDir)
		sb.WriteByte('\n')
	}
	if len(copiedNames) > 0 {
		sb.WriteString("Copied into workspace root: ")
		sb.WriteString(strings.Join(copiedNames, ", "))
		sb.WriteByte('\n')
	}
	if len(seededNames) > 0 {
		sb.WriteString("Seeded files in workspace: ")
		sb.WriteString(strings.Join(seededNames, ", "))
		sb.WriteByte('\n')
	}
	if len(roPaths) > 0 {
		sb.WriteString("Attached read-only reference paths (do not modify):\n")
		for _, p := range roPaths {
			sb.WriteString("- ")
			sb.WriteString(p)
			sb.WriteByte('\n')
		}
	}
	sb.WriteString("</subagent-workspace>")
	return sb.String()
}

func normalizeHostPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return filepath.Clean(resolved), nil
	}
	return abs, nil
}

func validateSubAgentRelPath(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("path must not be empty")
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("path must be relative")
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes workspace")
	}
	return clean, nil
}

func populateSubAgentCopies(tmpDir string, copyPaths []string) ([]string, error) {
	if len(copyPaths) == 0 {
		return nil, nil
	}
	usedNames := map[string]struct{}{}
	var names []string
	for _, src := range copyPaths {
		info, err := os.Stat(src)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", src, err)
		}
		base := filepath.Base(src)
		if _, exists := usedNames[base]; exists {
			return nil, fmt.Errorf("duplicate workspace copy name %q", base)
		}
		usedNames[base] = struct{}{}
		dst := filepath.Join(tmpDir, base)
		if info.IsDir() {
			if err := copyDirInto(src, dst); err != nil {
				return nil, err
			}
			names = append(names, base+"/")
		} else {
			if err := copyFileInto(src, dst, info.Mode()); err != nil {
				return nil, err
			}
			names = append(names, base)
		}
	}
	slices.Sort(names)
	return names, nil
}

func populateSubAgentFiles(tmpDir string, files map[string][]byte) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rel := range keys {
		dst := filepath.Join(tmpDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, files[rel], 0o644); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func copyDirInto(srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == srcRoot {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		// Skip symlinks inside copied trees to prevent escaping srcRoot.
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFileInto(path, dst, info.Mode())
	})
}

func copyFileInto(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	perm := mode.Perm() | 0o600 // ensure sub-agent can edit its own scratch copy
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
