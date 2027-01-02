// Package axle is the Go SDK assembly backbone for embedding the Axle AI Agent Harness.
//
// Use axle.Open for turnkey assembly with safe defaults; the returned *axle.Harness
// is the single public execution facade over the stateless runtime microkernel and
// autonomous domain subsystems (llmprovider, prompt, session, tool, permission,
// policy, workspace, skill, observe, mcpclient). Bare-metal callers may invoke
// runtime.Run directly with only a runtime.Model.
package axle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/workspace"
)

// Compile-time verification that autonomous subsystems satisfy runtime kernel ports.
var (
	_ runtime.Conversation = (*session.Conversation)(nil)
	_ runtime.Compactor    = (*session.Conversation)(nil)
	_ runtime.Checkpointer = (*session.Conversation)(nil)
	_ runtime.ToolRunner   = (*tool.Runner)(nil)
	_ runtime.BatchResumer = (*tool.Runner)(nil)
	_ runtime.Inbox        = (*steerQueue)(nil)
)

// --- Config ---

// Config assembles an Axle Harness by domain subsystem.
type Config struct {
	Model      ModelConfig
	Prompt     PromptConfig
	Tools      ToolsConfig
	Skills     SkillsConfig
	Workspace  WorkspaceConfig
	Permission PermissionConfig
	Policies   PolicyConfig
	Session    SessionConfig
	Sinks      []runtime.EventSink
}

// ModelConfig configures model selection, providers/routing, and model middleware.
type ModelConfig struct {
	Model       string                    // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	LLMProvider runtime.LLMProvider       // custom LLMProvider or shared *llmprovider.Router (takes precedence over Router)
	Router      llmprovider.RouterConfig  // built-in multi-provider config (call .WithEnv() to read env vars)
	Reasoning   runtime.ReasoningEffort   // none | low | medium (default) | high | max
	MaxTokens   int                       // optional per-step output token cap
	Middlewares []runtime.ModelMiddleware // middleware wrapping Model.Generate
	Retry       runtime.RetryPolicy       // custom retry/backoff policy
}

// PromptConfig configures static instructions, cache-friendly reminders, and prompt composition.
type PromptConfig struct {
	Instructions   string                      // replaces prompt.DefaultBaseInstructions when non-empty
	RunReminders   []runtime.Reminder          // run-wide ephemeral <system-reminder> providers
	StepReminders  []runtime.Reminder          // single-step transient <system-reminder> providers
	Composer       runtime.PromptComposer      // overrides default prompt.NewComposer(...)
	ProjectContext prompt.ProjectContextSource // nil auto-loads AGENTS.md; prompt.NoProjectContext() disables
}

// ToolsConfig configures Go tools, dynamic tool sources, truncator, and tool middleware.
type ToolsConfig struct {
	Static         []runtime.Tool            // static Go tools (same name overrides built-ins)
	Sources        []runtime.ToolSource      // step-dynamic ToolSources
	Truncator      tool.OutputTruncator      // optional tool output truncator override
	Interceptors   []runtime.ToolInterceptor // middleware wrapping Tool.Execute
	MaxConcurrency int                       // max concurrent read-only tool calls per step (default 8)
	Timeout        time.Duration             // per-tool execution timeout (default 5m; negative disables). Built-in bash inherits this clock.
}

// SkillsConfig attaches lazy-loaded Agent Skills across Tools (load_skill),
// Prompt (<available_skills>), and Workspace (automatic read-only mounts).
type SkillsConfig struct {
	Sources []skill.Source
}

// WorkspaceConfig configures the workspace directory, filesystem, and shell execution.
// Leaving Workspace at its zero value creates an isolated temporary workspace cleaned up on Close().
type WorkspaceConfig struct {
	Cwd               string                  // mounted directory (empty = isolated temp workspace cleaned up on Close)
	DisableWorkspace  bool                    // disables workspace, temp dir creation, and all built-in file/shell tools
	ExtraWritableDirs []string                // additional writable directories beyond Cwd
	ReadOnlyDirs      []string                // additional read-only directories (skill dirs are auto-added)
	FS                workspace.FS            // overrides default workspace.LocalFS
	Exec              workspace.Exec          // overrides default agsh shell executor
	Shell             *workspace.ShellOptions // optional runtime knobs for built-in agsh executor
}

// PermissionConfig configures permission rules, checkers, and approvals.
type PermissionConfig struct {
	Rules    *permission.Rules           // mode baseline plus path/command/sandbox delta (nil = standard)
	Checkers []runtime.PermissionChecker // evaluated inside Engine ahead of Mode/agsh; return PermissionPass to fall through
	Approver runtime.Approver            // sync/async approval handler (nil fails closed on Ask; use runtime.SuspendApprover for async)
}

// PolicyConfig configures loop governance. An empty Chain uses policy.DefaultPolicies();
// a non-empty Chain is the complete policy chain—use policy.WithGuards(...) to customize.
type PolicyConfig struct {
	Chain []runtime.Policy
}

// SessionConfig configures conversation persistence and context-window compaction.
// Leaving Session at its zero value keeps sessions in memory with automatic compaction and recall.
type SessionConfig struct {
	Dir             string               // local JSONL + blobs/ storage directory (ignored if Store is set)
	Store           runtime.SessionStore // custom SessionStore backend
	Engine          session.Engine       // custom compaction engine (overrides session.DefaultCompactionEngine)
	AsyncCompaction bool                 // enables post-run background pre-compaction when true
}

// --- Run & Resume Contracts ---

type RunInput struct {
	SessionID      string
	Blocks         []runtime.ContentBlock
	Model          string
	ContextWindow  int
	Reasoning      runtime.ReasoningEffort
	Reminder       string
	ResponseFormat *runtime.ResponseFormat
	NoPersist      bool
	SessionStore   runtime.SessionStore
	Sink           runtime.EventSink
	Approver       runtime.Approver
	Meta           map[string]any
}

type ResumeInput struct {
	SessionID      string
	Token          string
	Approved       *bool
	RejectReason   string
	ToolResult     *runtime.ToolResult
	Model          string
	ContextWindow  int
	Reasoning      runtime.ReasoningEffort
	Reminder       string
	ResponseFormat *runtime.ResponseFormat
	Sink           runtime.EventSink
	Approver       runtime.Approver
	Meta           map[string]any
}

// --- Harness ---

// Harness is Axle's assembled SDK facade combining the runtime microkernel,
// model & tool pipelines, autonomous session.Service, permission engine, shell,
// and active-run steering table.
type Harness struct {
	Router *llmprovider.Router
	Store  runtime.SessionStore

	sessions        *session.Service
	modelName       string
	reasoning       runtime.ReasoningEffort
	maxTokens       int
	modelBase       runtime.Model
	defaultPromptMW runtime.ModelMiddleware
	promptComposer  runtime.PromptComposer
	runReminders    []runtime.Reminder
	stepReminders   []runtime.Reminder
	toolStatic      []runtime.Tool
	toolSources     []runtime.ToolSource
	toolIntercepts  []runtime.ToolInterceptor
	toolTruncator   tool.OutputTruncator
	maxConcurrency  int
	toolTimeout     time.Duration
	approver        runtime.Approver
	policies        []runtime.Policy
	baseSink        runtime.EventSink
	skills          []skill.Source
	cwd             string
	engine          *permission.Engine
	shell           workspace.ShellController
	explicitNetwork *agsh.NetworkMode

	liveMu        sync.RWMutex
	provider      runtime.LLMProvider
	contextWindow int
	permChecker   runtime.PermissionChecker

	modeMu    sync.Mutex
	active    activeRunTable
	closeOnce sync.Once
	closeErr  error
	closeFn   func() error
}

// Open builds a Harness from resource-grouped host config and optional
// runtime.Extension modules (such as mcpclient.WithServers). It does not read
// ~/.config/axle or scan home skill directories, and performs no network
// model-list requests during startup.
func Open(ctx context.Context, cfg Config, extensions ...runtime.Extension) (*Harness, error) {
	if cfg.Permission.Rules != nil {
		if _, err := cfg.Permission.Rules.EffectiveMode(); err != nil {
			return nil, fmt.Errorf("axle: %w", err)
		}
	}
	effectiveReasoning, err := validateReasoningEffort("axle", cfg.Model.Reasoning)
	if err != nil {
		return nil, err
	}

	cwd, ephemeralCwd, err := resolveWorkspaceDir(cfg.Workspace)
	if err != nil {
		return nil, err
	}

	cleanupOnErr := func(closers []func() error) {
		for i := len(closers) - 1; i >= 0; i-- {
			_ = closers[i]()
		}
		if ephemeralCwd != "" {
			_ = os.RemoveAll(ephemeralCwd)
		}
	}

	baseSink := collectSinks(cfg.Sinks)

	reg := &extensionRegistrar{cwd: cwd, sink: baseSink}
	for _, ext := range extensions {
		if ext == nil {
			continue
		}
		if err := ext.Install(ctx, reg); err != nil {
			cleanupOnErr(reg.closers)
			return nil, err
		}
	}

	prov, router, modelName, contextWindow := resolveLLMProviderAndModel(cfg.Model.LLMProvider, cfg.Model.Router, cfg.Model.Model)

	st, sessionEng, err := resolveSession(cfg.Session)
	if err != nil {
		cleanupOnErr(reg.closers)
		return nil, err
	}

	skills := filterSkills(cfg.Skills.Sources)

	toolTimeout := resolveToolTimeout(cfg.Tools.Timeout)
	wsAssembly, err := assembleWorkspace(ctx, workspaceAssemblyParams{
		cwd:               cwd,
		disableWorkspace:  cfg.Workspace.DisableWorkspace,
		extraWritableDirs: cfg.Workspace.ExtraWritableDirs,
		readOnlyDirs:      cfg.Workspace.ReadOnlyDirs,
		skills:            skills,
		fs:                cfg.Workspace.FS,
		exec:              cfg.Workspace.Exec,
		shell:             cfg.Workspace.Shell,
		permission:        cfg.Permission,
		toolTimeout:       toolTimeout,
	})
	if err != nil {
		cleanupOnErr(reg.closers)
		return nil, err
	}

	tools := wsAssembly.tools
	if len(cfg.Tools.Static) > 0 {
		tools = append(tools, cfg.Tools.Static...)
	}

	var toolSources []runtime.ToolSource
	if len(skills) > 0 {
		toolSources = append(toolSources, skill.NewToolSource(skills...))
	}
	toolSources = append(toolSources, cfg.Tools.Sources...)
	toolSources = append(toolSources, reg.toolSources...)

	var toolInterceptors []runtime.ToolInterceptor
	if !cfg.Workspace.DisableWorkspace && (cwd != "" || len(cfg.Workspace.ExtraWritableDirs) > 0 || len(cfg.Workspace.ReadOnlyDirs) > 0) {
		toolInterceptors = append(toolInterceptors, parentWorkspaceInterceptor(parentWorkspace{
			cwd:               cwd,
			extraWritableDirs: cfg.Workspace.ExtraWritableDirs,
			readOnlyDirs:      cfg.Workspace.ReadOnlyDirs,
		}))
	}
	toolInterceptors = append(toolInterceptors, cfg.Tools.Interceptors...)

	maxConc := cfg.Tools.MaxConcurrency
	if maxConc <= 0 {
		maxConc = runtime.DefaultMaxToolConcurrency
	}
	effTimeout := toolTimeout
	if effTimeout < 0 {
		effTimeout = 0
	}

	policies := cfg.Policies.Chain
	if len(policies) == 0 {
		policies = policy.DefaultPolicies()
	}

	approver := cfg.Permission.Approver
	if approver == nil {
		approver = runtime.DenyApprover()
	}

	h := &Harness{
		Router:          router,
		Store:           st,
		modelName:       modelName,
		reasoning:       effectiveReasoning,
		maxTokens:       cfg.Model.MaxTokens,
		toolStatic:      tools,
		toolSources:     toolSources,
		toolIntercepts:  toolInterceptors,
		toolTruncator:   cfg.Tools.Truncator,
		maxConcurrency:  maxConc,
		toolTimeout:     effTimeout,
		approver:        approver,
		policies:        policies,
		baseSink:        baseSink,
		skills:          skills,
		cwd:             cwd,
		engine:          wsAssembly.engine,
		shell:           wsAssembly.shell,
		explicitNetwork: wsAssembly.explicitNetwork,
		provider:        prov,
		contextWindow:   contextWindow,
		permChecker:     wsAssembly.checker,
	}

	rawModel := llmprovider.NewDynamicModel(h.getLLMProvider, cfg.Model.Retry)
	// Budget-tracked raw model shared by both main turns and compaction summaries.
	trackedBase := llmprovider.Chain(rawModel, policy.BudgetMiddleware(nil))

	h.promptComposer = buildPromptComposer(cfg, cwd, ephemeralCwd, skills)
	h.runReminders = append([]runtime.Reminder(nil), cfg.Prompt.RunReminders...)
	h.stepReminders = append([]runtime.Reminder(nil), cfg.Prompt.StepReminders...)
	h.modelBase = llmprovider.Chain(trackedBase, cfg.Model.Middlewares...)
	defaultRunReminders := make([]runtime.Reminder, 0, len(h.runReminders)+1)
	defaultRunReminders = append(defaultRunReminders, session.NewRecallCueReminder(st))
	defaultRunReminders = append(defaultRunReminders, h.runReminders...)
	h.defaultPromptMW = prompt.Middleware(h.promptComposer, defaultRunReminders, h.stepReminders)

	h.sessions = session.NewService(session.ServiceConfig{
		Store:         st,
		Engine:        sessionEng,
		DefaultMeta:   runtime.SessionMeta{Cwd: cwd, Model: modelName},
		DefaultModel:  modelName,
		Model:         trackedBase,
		ContextWindow: h.ContextWindow,
		MaxTokens:     cfg.Model.MaxTokens,
		AsyncCompact:  cfg.Session.AsyncCompaction,
	})

	closers := reg.closers
	closeShell := wsAssembly.closeShell
	h.closeFn = func() error {
		var errs []error
		if err := h.sessions.Close(); err != nil {
			errs = append(errs, err)
		}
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
	}
	return h, nil
}

// --- Execution, Steering & Suspend/Resume ---

// RunText is a convenience wrapper for running a single text prompt on sessionID.
func (h *Harness) RunText(ctx context.Context, sessionID, text string) (*runtime.RunResult, error) {
	return h.Run(ctx, RunInput{
		SessionID: sessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(text)},
	})
}

// Run executes one turn on sessionID through the runtime microkernel.
func (h *Harness) Run(ctx context.Context, in RunInput) (*runtime.RunResult, error) {
	model := h.resolveModel(in.Model)
	reasoning := h.resolveReasoning(h.reasoning, in.Reasoning)
	contextWindow := h.resolveContextWindow(model, in.ContextWindow)
	meta := cloneMeta(in.Meta)

	conv, release, err := h.sessions.Open(ctx, in.SessionID, session.OpenOptions{
		Model:         model,
		ContextWindow: contextWindow,
		Meta:          meta,
		Ephemeral:     in.NoPersist,
		Store:         in.SessionStore,
	})
	if err != nil {
		return nil, err
	}
	defer release()

	return h.execute(ctx, conv, execParams{
		ephemeral:      in.NoPersist,
		model:          model,
		reasoning:      reasoning,
		blocks:         in.Blocks,
		reminder:       in.Reminder,
		responseFormat: in.ResponseFormat,
		sink:           in.Sink,
		approver:       in.Approver,
		meta:           meta,
	})
}

// ResumeSuspended continues a suspended session from its persisted PendingBatch—even
// from a brand-new Harness or process—after an external approval or async tool completes.
func (h *Harness) ResumeSuspended(ctx context.Context, in ResumeInput) (*runtime.RunResult, error) {
	if strings.TrimSpace(in.SessionID) == "" {
		return nil, runtime.ErrNoPendingAction
	}
	conv, release, err := h.sessions.Open(ctx, in.SessionID, session.OpenOptions{
		Model:         in.Model,
		ContextWindow: in.ContextWindow,
		Meta:          in.Meta,
		MustExist:     true,
		AllowPending:  true,
	})
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, runtime.ErrNoPendingAction
		}
		return nil, err
	}
	defer release()

	cp := conv.Pending()
	if cp == nil {
		return nil, runtime.ErrNoPendingAction
	}

	model := h.resolveModel(cp.Model)
	if in.Model != "" && in.Model != "default" {
		model = in.Model
	}
	if cw := h.resolveContextWindow(model, in.ContextWindow); cw > 0 {
		conv.SetContextWindow(cw)
	}
	baseReasoning := cp.Reasoning
	if baseReasoning == "" {
		baseReasoning = h.reasoning
	}
	reasoning := h.resolveReasoning(baseReasoning, in.Reasoning)
	meta := cloneMeta(in.Meta)

	return h.execute(ctx, conv, execParams{
		model:          model,
		reasoning:      reasoning,
		reminder:       in.Reminder,
		responseFormat: in.ResponseFormat,
		sink:           in.Sink,
		approver:       in.Approver,
		meta:           meta,
		resume: &runtime.ResumeDecision{
			Token:        in.Token,
			Approved:     in.Approved,
			RejectReason: in.RejectReason,
			ToolResult:   in.ToolResult,
		},
	})
}

type execParams struct {
	ephemeral      bool
	model          string
	reasoning      runtime.ReasoningEffort
	blocks         []runtime.ContentBlock
	reminder       string
	responseFormat *runtime.ResponseFormat
	sink           runtime.EventSink
	approver       runtime.Approver
	meta           map[string]any
	resume         *runtime.ResumeDecision
}

func (h *Harness) execute(ctx context.Context, conv *session.Conversation, p execParams) (*runtime.RunResult, error) {
	runID := uuid.NewString()
	sessionID := conv.SessionID()

	sink := combineSinks(h.baseSink, p.sink)
	ctx = runtime.WithRunContext(ctx, runtime.RunInfo{
		RunID:     runID,
		SessionID: sessionID,
		Meta:      p.meta,
	}, sink)
	effApprover := h.approver
	if p.approver != nil {
		effApprover = p.approver
	}
	if effApprover != nil {
		ctx = runtime.WithRunApprover(ctx, effApprover)
	}

	// Shared live token budget covers parent, compaction, and concurrent sub-agents.
	runBudget := policy.NewSharedBudget(policy.MaxTokenLimit(h.policies...))
	ctx = policy.WithSharedBudget(ctx, runBudget)

	var (
		inbox        runtime.Inbox
		hasInterrupt func() bool
	)
	if !p.ephemeral {
		sq := h.active.register(sessionID)
		defer h.active.unregister(sessionID, sq)
		inbox = sq
		hasInterrupt = sq.hasInterrupt
	}

	runToolSources := make([]runtime.ToolSource, 0, len(h.toolSources)+1)
	runToolSources = append(runToolSources, session.NewRecallToolSource(conv.Store()))
	runToolSources = append(runToolSources, h.toolSources...)

	reg := tool.NewRegistry(h.toolStatic, runToolSources)
	toolRunner := tool.NewRunner(tool.RunnerConfig{
		Resolve:        reg.Resolve,
		Permission:     h.getPermissionChecker,
		Approver:       effApprover,
		Interceptors:   h.toolIntercepts,
		MaxConcurrency: h.maxConcurrency,
		Timeout:        h.toolTimeout,
		HasInterrupt:   hasInterrupt,
		Truncator:      h.toolTruncator,
	})

	promptMW := h.defaultPromptMW
	if conv.Store() != h.Store {
		runReminders := make([]runtime.Reminder, 0, len(h.runReminders)+1)
		runReminders = append(runReminders, session.NewRecallCueReminder(conv.Store()))
		runReminders = append(runReminders, h.runReminders...)
		promptMW = prompt.Middleware(h.promptComposer, runReminders, h.stepReminders)
	}
	modelPipe := promptMW(h.modelBase)

	chain := make([]runtime.Policy, 0, len(h.policies)+1)
	chain = append(chain, policy.BudgetGuard(runBudget))
	chain = append(chain, h.policies...)
	runPolicy := policy.NewRunPolicy(policy.Chain(chain...), h.maxConcurrency)

	res, err := runtime.Run(ctx, runtime.Deps{
		Model:        modelPipe,
		Conversation: conv,
		Tools:        toolRunner,
		Policy:       runPolicy,
		Inbox:        inbox,
	}, runtime.RunInput{
		RunID:          runID,
		SessionID:      sessionID,
		Blocks:         p.blocks,
		Model:          p.model,
		Reasoning:      p.reasoning,
		MaxTokens:      h.maxTokens,
		Reminder:       p.reminder,
		ResponseFormat: p.responseFormat,
		Resume:         p.resume,
		Meta:           p.meta,
	})
	if res != nil {
		res.ContextWindow = conv.ContextWindow()
	}
	if !p.ephemeral && res != nil && res.StopReason != runtime.StopSuspended {
		_, _, _ = conv.FlushStaged(ctx)
	}
	if !p.ephemeral && err == nil && res != nil && res.StopReason == runtime.StopEndTurn {
		conv.ScheduleAsync(ctx)
	}
	return res, err
}

// Steer injects an immediate steering message (SteerInterrupt) into a running session.
func (h *Harness) Steer(sessionID string, blocks ...runtime.ContentBlock) bool {
	return h.steerWithMode(sessionID, runtime.SteerInterrupt, blocks...)
}

// FollowUp queues a follow-up message (SteerFollowUp) processed after the current turn.
func (h *Harness) FollowUp(sessionID string, blocks ...runtime.ContentBlock) bool {
	return h.steerWithMode(sessionID, runtime.SteerFollowUp, blocks...)
}

// IsRunning reports whether sessionID currently has an active run accepting steering.
func (h *Harness) IsRunning(sessionID string) bool {
	if h == nil || sessionID == "" {
		return false
	}
	sq := h.active.get(sessionID)
	if sq == nil {
		return false
	}
	sq.mu.Lock()
	active := !sq.closed
	sq.mu.Unlock()
	return active
}

func (h *Harness) steerWithMode(sessionID string, mode runtime.SteerMode, blocks ...runtime.ContentBlock) bool {
	if h == nil || sessionID == "" || len(blocks) == 0 {
		return false
	}
	sq := h.active.get(sessionID)
	if sq == nil {
		return false
	}
	return sq.enqueue(mode, blocks)
}

// Pending returns sessionID's active unresolved PendingAction, or (nil, nil).
func (h *Harness) Pending(ctx context.Context, sessionID string) (*runtime.PendingAction, error) {
	if h == nil || h.sessions == nil {
		return nil, nil
	}
	return h.sessions.Pending(ctx, sessionID)
}

// CancelPending resolves an unresolved suspended batch with cancelled tool results.
func (h *Harness) CancelPending(ctx context.Context, sessionID, reason string) error {
	if h == nil || h.sessions == nil {
		return runtime.ErrNoPendingAction
	}
	return h.sessions.CancelPending(ctx, sessionID, reason)
}

// --- Accessors & Live Mutators ---

func (h *Harness) SessionService() *session.Service {
	if h == nil {
		return nil
	}
	return h.sessions
}

func (h *Harness) SessionStore() runtime.SessionStore {
	if h == nil {
		return nil
	}
	return h.Store
}

func (h *Harness) ContextWindow() int {
	if h == nil {
		return 0
	}
	h.liveMu.RLock()
	cw := h.contextWindow
	h.liveMu.RUnlock()
	return cw
}

func (h *Harness) SetContextWindow(tokens int) {
	if h == nil {
		return
	}
	if tokens < 0 {
		tokens = 0
	}
	h.liveMu.Lock()
	h.contextWindow = tokens
	h.liveMu.Unlock()
}

func (h *Harness) SetPermissionChecker(checker runtime.PermissionChecker) {
	if h == nil || checker == nil {
		return
	}
	h.liveMu.Lock()
	h.permChecker = checker
	h.liveMu.Unlock()
}

func (h *Harness) SetAsyncCompaction(enabled bool) {
	if h == nil || h.sessions == nil {
		return
	}
	h.sessions.SetAsyncCompaction(enabled)
}

func (h *Harness) Cwd() string {
	if h == nil {
		return ""
	}
	return h.cwd
}

func (h *Harness) Skills(ctx context.Context) ([]skill.Meta, error) {
	if h == nil || len(h.skills) == 0 {
		return nil, nil
	}
	return skill.List(ctx, h.skills...)
}

// SetPermissionMode updates the active restriction level across the backing
// permission.Engine, PathGuard, and agsh OS sandbox atomically.
func (h *Harness) SetPermissionMode(mode permission.Mode) error {
	if h == nil {
		return nil
	}
	parsed, ok := permission.ParseMode(string(mode))
	if !ok {
		return fmt.Errorf("unknown permission mode: %q (want readonly|supervised|standard|permissive)", mode)
	}

	h.modeMu.Lock()
	defer h.modeMu.Unlock()

	if h.engine != nil {
		if err := h.engine.ApplyMode(parsed); err != nil {
			return err
		}
		h.liveMu.Lock()
		h.permChecker = h.engine
		h.liveMu.Unlock()
	}

	if h.shell != nil {
		allowWrite := parsed != permission.ModeReadOnly
		nextNet := agsh.NetworkAll
		if !allowWrite {
			nextNet = agsh.NetworkNone
		} else if h.explicitNetwork != nil {
			nextNet = *h.explicitNetwork
		}
		h.shell.SetAllowWrite(allowWrite)
		h.shell.SetNetworkMode(nextNet)
	}
	return nil
}

func (h *Harness) PermissionEngine() *permission.Engine {
	if h == nil {
		return nil
	}
	return h.engine
}

func (h *Harness) ShellEnvironmentInfo() agsh.EnvironmentInfo {
	if h == nil || h.shell == nil {
		return agsh.EnvironmentInfo{}
	}
	return h.shell.EnvironmentInfo()
}

func (h *Harness) Close() error {
	if h == nil {
		return nil
	}
	h.closeOnce.Do(func() {
		if h.closeFn != nil {
			h.closeErr = h.closeFn()
		}
	})
	return h.closeErr
}

// MaybeRunTrampoline handles internal OS sandbox child trampoline re-exec when
// invoked by agsh (Linux Landlock). Call once at the very start of main().
func MaybeRunTrampoline() {
	agsh.MaybeRunTrampoline()
}

func (h *Harness) getLLMProvider() runtime.LLMProvider {
	h.liveMu.RLock()
	p := h.provider
	h.liveMu.RUnlock()
	return p
}

func (h *Harness) getPermissionChecker() runtime.PermissionChecker {
	h.liveMu.RLock()
	c := h.permChecker
	h.liveMu.RUnlock()
	return c
}

func (h *Harness) resolveModel(override string) string {
	if override != "" && override != "default" {
		return override
	}
	return h.modelName
}

func (h *Harness) resolveContextWindow(model string, override int) int {
	if override > 0 {
		return override
	}
	if model != "" && model != h.modelName && h.Router != nil {
		if info, ok := h.Router.LookupPresetModel(model); ok && info.ContextWindow > 0 {
			return info.ContextWindow
		}
	}
	return h.ContextWindow()
}

func (h *Harness) resolveReasoning(base, override runtime.ReasoningEffort) runtime.ReasoningEffort {
	r := runtime.NormalizeReasoningEffort(base)
	if parsed, ok := runtime.ParseReasoningEffort(string(override)); ok {
		return parsed
	}
	return r
}

// --- Internal Assembly ---

type extensionRegistrar struct {
	cwd         string
	sink        runtime.EventSink
	toolSources []runtime.ToolSource
	closers     []func() error
}

func (r *extensionRegistrar) Cwd() string             { return r.cwd }
func (r *extensionRegistrar) Sink() runtime.EventSink { return r.sink }
func (r *extensionRegistrar) AddToolSources(s ...runtime.ToolSource) {
	for _, src := range s {
		if src != nil {
			r.toolSources = append(r.toolSources, src)
		}
	}
}
func (r *extensionRegistrar) OnClose(fn func() error) {
	if fn != nil {
		r.closers = append(r.closers, fn)
	}
}

type workspaceAssemblyParams struct {
	cwd               string
	disableWorkspace  bool
	extraWritableDirs []string
	readOnlyDirs      []string
	envSet            map[string]string
	skills            []skill.Source
	fs                workspace.FS
	exec              workspace.Exec
	shell             *workspace.ShellOptions
	permission        PermissionConfig
	toolTimeout       time.Duration
}

type workspaceAssembly struct {
	tools           []runtime.Tool
	engine          *permission.Engine
	checker         runtime.PermissionChecker
	explicitNetwork *agsh.NetworkMode
	shell           workspace.ShellController
	closeShell      func() error
}

func assembleWorkspace(ctx context.Context, p workspaceAssemblyParams) (workspaceAssembly, error) {
	var rules permission.Rules
	if p.permission.Rules != nil {
		rules = *p.permission.Rules
	}
	effectiveMode, err := rules.EffectiveMode()
	if err != nil {
		return workspaceAssembly{}, fmt.Errorf("axle permission: %w", err)
	}
	if rules.Mode == "" {
		rules.Mode = effectiveMode
	}

	var layered []runtime.PermissionChecker
	for _, pol := range p.permission.Checkers {
		if pol != nil {
			layered = append(layered, pol)
		}
	}

	if p.disableWorkspace {
		var cmdRules []permission.CommandRule
		for _, pref := range rules.Command.Deny {
			cmdRules = append(cmdRules, permission.CommandRule{Action: runtime.PermissionDeny, Prefix: pref})
		}
		for _, pref := range rules.Command.Ask {
			cmdRules = append(cmdRules, permission.CommandRule{Action: runtime.PermissionAsk, Prefix: pref})
		}
		for _, pref := range rules.Command.Allow {
			cmdRules = append(cmdRules, permission.CommandRule{Action: runtime.PermissionAllow, Prefix: pref})
		}
		eng := permission.NewEngine(permission.EngineConfig{
			Mode:           effectiveMode,
			CommandRules:   cmdRules,
			PreflightShell: true,
			Checkers:       layered,
		})
		return workspaceAssembly{
			engine:  eng,
			checker: eng,
		}, nil
	}

	roDirs := append([]string(nil), p.readOnlyDirs...)
	for _, src := range p.skills {
		roDirs = append(roDirs, skillDirsFromSource(ctx, src)...)
	}

	cwd := strings.TrimSpace(p.cwd)
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return workspaceAssembly{}, fmt.Errorf("axle permission: getwd: %w", err)
		}
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return workspaceAssembly{}, fmt.Errorf("axle permission: abs cwd: %w", err)
	}
	absCwd = filepath.Clean(absCwd)

	eng, err := rules.BuildEngineWithDirs(absCwd, roDirs, p.extraWritableDirs)
	if err != nil {
		return workspaceAssembly{}, fmt.Errorf("axle permission: %w", err)
	}
	eng.SetCheckers(layered)

	var explicitNet *agsh.NetworkMode
	if rawNet := strings.TrimSpace(rules.Sandbox.Network); rawNet != "" {
		if nm, ok := agsh.ParseNetworkMode(rawNet); ok {
			explicitNet = &nm
		}
	}

	var closeShell func() error
	var shellCtrl workspace.ShellController
	bashExec := p.exec
	if bashExec == nil {
		rtCfg, err := rules.BuildShellConfig(absCwd, eng)
		if err != nil {
			return workspaceAssembly{}, fmt.Errorf("axle permission: %w", err)
		}
		if len(p.envSet) > 0 {
			merged := make(map[string]string, len(rtCfg.Env.Set)+len(p.envSet))
			maps.Copy(merged, rtCfg.Env.Set)
			maps.Copy(merged, p.envSet)
			rtCfg.Env.Set = merged
		}
		agCfg := workspace.AgshConfig{
			Shell:          rtCfg,
			DefaultTimeout: p.toolTimeout,
			BuildHooks: func(aud agsh.AuditSink) agsh.Hooks {
				return permission.NewShellHooks(eng, p.permission.Approver, aud)
			},
		}
		if p.shell != nil {
			agCfg.ShellOptions = *p.shell
		}
		agExec, err := workspace.NewAgshExec(agCfg)
		if err != nil {
			return workspaceAssembly{}, fmt.Errorf("axle agsh: %w", err)
		}
		closeShell = agExec.Close
		shellCtrl = agExec
		bashExec = agExec
		if art := strings.TrimSpace(agExec.ArtifactDir()); art != "" {
			if pg := eng.PathGuard(); pg != nil {
				pg.AllowRead(art)
			}
		}
	} else if ctrl, ok := bashExec.(workspace.ShellController); ok {
		shellCtrl = ctrl
	}

	var fs workspace.FS = p.fs
	if fs == nil {
		fs = workspace.NewLocalFS(absCwd, p.extraWritableDirs...).WithPathGuard(eng.PathGuard())
	}
	if p.exec != nil {
		eng.EnableShellPreflight()
	}
	return workspaceAssembly{
		tools:           builtin.DefaultWorkspaceTools(fs, bashExec),
		engine:          eng,
		checker:         eng,
		explicitNetwork: explicitNet,
		shell:           shellCtrl,
		closeShell:      closeShell,
	}, nil
}

func newResolvedTempDir(pattern string) (string, error) {
	tmp, err := os.MkdirTemp("", pattern)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(tmp); rerr == nil {
		tmp = filepath.Clean(resolved)
	}
	return tmp, nil
}

func resolveWorkspaceDir(ws WorkspaceConfig) (cwd, ephemeral string, err error) {
	cwd = strings.TrimSpace(ws.Cwd)
	if !ws.DisableWorkspace && cwd == "" {
		tmp, err := newResolvedTempDir("axle-ws-*")
		if err != nil {
			return "", "", fmt.Errorf("axle temp workspace: %w", err)
		}
		return tmp, tmp, nil
	}
	return cwd, "", nil
}

func validateReasoningEffort(label string, eff runtime.ReasoningEffort) (runtime.ReasoningEffort, error) {
	if eff == "" {
		return runtime.DefaultReasoning, nil
	}
	parsed, ok := runtime.ParseReasoningEffort(string(eff))
	if !ok {
		return "", fmt.Errorf("%s: unknown reasoning effort %q (want none|low|medium|high|max)", label, eff)
	}
	return parsed, nil
}

func filterSkills(raw []skill.Source) []skill.Source {
	var out []skill.Source
	for _, s := range raw {
		if s != nil {
			out = append(out, s)
		}
	}
	return out
}

func resolveLLMProviderAndModel(prov runtime.LLMProvider, routerCfg llmprovider.RouterConfig, modelName string) (runtime.LLMProvider, *llmprovider.Router, string, int) {
	var router *llmprovider.Router
	if prov == nil {
		router = llmprovider.BuildRouter(routerCfg)
		prov = router
	} else if r, ok := prov.(*llmprovider.Router); ok {
		router = r
	}
	model := strings.TrimSpace(modelName)
	if model == "" || model == "default" {
		model = strings.TrimSpace(routerCfg.DefaultModel)
	}
	if model == "" || model == "default" {
		model = routerCfg.InferDefaultModel()
	}
	if (model == "" || model == "default") && router != nil {
		model = router.DefaultModel()
	}
	contextWindow := 0
	if router != nil && model != "" {
		if info, ok := router.LookupPresetModel(model); ok && info.ContextWindow > 0 {
			contextWindow = info.ContextWindow
		}
	}
	return prov, router, model, contextWindow
}

func resolveSession(cfg SessionConfig) (runtime.SessionStore, session.Engine, error) {
	eng := cfg.Engine
	if eng == nil {
		eng = session.DefaultCompactionEngine()
	}
	if cfg.Store != nil {
		return cfg.Store, eng, nil
	}
	if dir := strings.TrimSpace(cfg.Dir); dir != "" {
		st, err := store.NewJSONLStore(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("axle session store: %w", err)
		}
		return st, eng, nil
	}
	return store.NewMemoryStore(), eng, nil
}

func resolveToolTimeout(d time.Duration) time.Duration {
	if d < 0 {
		return -1
	}
	if d > 0 {
		return d
	}
	return runtime.DefaultToolTimeout
}

func collectSinks(raw []runtime.EventSink) runtime.EventSink {
	var list []runtime.EventSink
	for _, s := range raw {
		if s != nil {
			list = append(list, s)
		}
	}
	if len(list) == 0 {
		return nil
	}
	// Serialize emissions across extensions (e.g. MCP progress handlers) and
	// concurrent runs so callers can pass non-thread-safe EventSinks safely.
	var mu sync.Mutex
	return runtime.EventSinkFunc(func(ev runtime.Event) {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range list {
			s.Emit(ev)
		}
	})
}

func combineSinks(base, extra runtime.EventSink) runtime.EventSink {
	if base == nil {
		return extra
	}
	if extra == nil {
		return base
	}
	return runtime.EventSinkFunc(func(ev runtime.Event) {
		base.Emit(ev)
		extra.Emit(ev)
	})
}

func buildPromptComposer(cfg Config, cwd, ephemeralCwd string, skills []skill.Source) runtime.PromptComposer {
	if cfg.Prompt.Composer != nil {
		return cfg.Prompt.Composer
	}
	instructions := strings.TrimSpace(cfg.Prompt.Instructions)
	if instructions == "" {
		instructions = prompt.DefaultBaseInstructions
	}
	projectCtx := cfg.Prompt.ProjectContext
	if projectCtx == nil && !cfg.Workspace.DisableWorkspace && ephemeralCwd == "" && cwd != "" {
		projectCtx = prompt.DefaultProjectContextSource()
	}
	maxConc := cfg.Tools.MaxConcurrency
	if maxConc <= 0 {
		maxConc = runtime.DefaultMaxToolConcurrency
	}
	return prompt.NewComposer(prompt.Config{
		Instructions:       instructions,
		Cwd:                cwd,
		ExtraWritableDirs:  cfg.Workspace.ExtraWritableDirs,
		ProjectContext:     projectCtx,
		Skills:             skill.PromptSectionSource(skills...),
		MaxToolConcurrency: maxConc,
	})
}

func skillDirsFromSource(ctx context.Context, src skill.Source) []string {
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

func cloneMeta(src map[string]any) map[string]any {
	out := map[string]any{}
	maps.Copy(out, src)
	return out
}
