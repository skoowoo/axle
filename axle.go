// Package axle is the Go SDK assembly root for embedding the Axle AI Agent Harness.
//
// Use axle.Open for turnkey assembly with safe defaults, and import focused
// subpackages (runtime, permission, provider, prompt, session, skill, tool,
// workspace, observe, mcpclient) directly for advanced customization.
package axle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

// ModelConfig configures model selection, providers/routing, and model-call middleware.
type ModelConfig struct {
	Model        string                     // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	LLMProvider  runtime.LLMProvider        // custom LLMProvider or shared *llmprovider.Router (takes precedence over Router)
	Router       llmprovider.RouterConfig   // built-in multi-provider config (call .WithEnv() to read env vars)
	Reasoning    runtime.ReasoningEffort    // none | low | medium (default) | high | max
	Interceptors []runtime.ModelInterceptor // middleware wrapping LLMProvider.Stream
	Retry        runtime.RetryPolicy        // custom retry/backoff policy
}

// PromptConfig configures static instructions, cache-friendly reminders, and prompt composition.
type PromptConfig struct {
	Instructions   string                       // replaces prompt.DefaultBaseInstructions when non-empty
	RunReminders   []runtime.RunReminder        // run-wide ephemeral <system-reminder> providers
	StepReminders  []runtime.StepReminder       // single-step transient <system-reminder> providers
	Composer       runtime.PromptComposer       // overrides default prompt.NewComposer()
	ProjectContext runtime.ProjectContextSource // nil auto-loads AGENTS.md; prompt.NoProjectContext() disables
}

// ToolsConfig configures Go tools, dynamic tool sources, skills, and tool middleware.
type ToolsConfig struct {
	Static           []runtime.Tool            // static Go tools (same name overrides built-ins)
	Sources          []runtime.ToolSource      // step-dynamic ToolSources
	Interceptors     []runtime.ToolInterceptor // middleware wrapping Tool.Execute
	Skills           []runtime.SkillSource     // lazy-loaded Agent Skills
	QuestionPrompter tool.QuestionPrompter     // when set, enables the built-in ask_user tool
	MaxConcurrency   int                       // max concurrent read-only tool calls per step (default 8)
	Timeout          time.Duration             // per-tool execution timeout (default 5m; negative disables). Built-in bash inherits this clock.
}

// ShellConfig configures runtime execution knobs of the built-in agsh executor.
// Permission rules, presets, and declarative rules belong in PermissionConfig.
type ShellConfig struct {
	Builtins    *agsh.BuiltinRegistry // optional pure-Go in-process commands exposed inside bash scripts
	BaseEnv     []string
	OutputLimit int
	ArtifactDir string
	AuditLog    string
	Audit       agsh.AuditSink
}

// WorkspaceConfig configures the workspace directory, filesystem, and shell execution.
// Leaving Workspace at its zero value creates an isolated temporary workspace cleaned up on Close().
type WorkspaceConfig struct {
	Cwd               string         // mounted directory (empty = isolated temp workspace cleaned up on Close)
	DisableWorkspace  bool           // disables workspace, temp dir creation, and all built-in file/shell tools
	ExtraWritableDirs []string       // additional writable directories beyond Cwd
	ReadOnlyDirs      []string       // additional read-only directories (skill dirs are auto-added)
	FS                workspace.FS   // overrides default workspace.LocalFS
	Exec              workspace.Exec // overrides default agsh shell executor
	Shell             *ShellConfig   // optional runtime knobs for built-in agsh executor
}

// PermissionConfig configures permission rules, checkers, and approvals.
type PermissionConfig struct {
	Rules    *permission.Rules           // mode baseline plus path/command/sandbox delta (nil = standard)
	Checkers []runtime.PermissionChecker // evaluated inside Engine ahead of Mode/agsh; return PermissionPass to fall through
	Approver runtime.Approver            // sync/async approval handler (nil fails closed on Ask; use runtime.SuspendApprover for async)
}

// StopConfig configures per-run execution budgets and termination guards.
// An empty StopConditions list uses MaxSteps(64) and RepeatFailLimit(3). A non-empty
// list is the complete guard set for the run.
type StopConfig struct {
	StopConditions []runtime.StopCondition
}

// SessionConfig configures conversation persistence and context compaction.
// Leaving Session at its zero value keeps sessions in memory with automatic compaction and recall.
type SessionConfig struct {
	Dir            string                 // local JSONL + blobs/ storage directory (ignored if Store is set)
	Store          runtime.SessionStore   // custom SessionStore backend (optional BlobReader / SessionForker)
	Compactor      runtime.Compactor      // overrides default session.SummaryCompactor
	CompactTrigger runtime.CompactTrigger // overrides default session.ThresholdTrigger(0.80)
}

// Config assembles an Axle Harness by domain resource.
type Config struct {
	Model      ModelConfig
	Prompt     PromptConfig
	Tools      ToolsConfig
	Workspace  WorkspaceConfig
	Permission PermissionConfig
	Stop       StopConfig
	Session    SessionConfig
	Sinks      []runtime.EventSink // lifecycle event subscribers
}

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

// Harness is an assembled Agent plus the resources Open created.
type Harness struct {
	Agent           *runtime.Agent
	Router          *llmprovider.Router
	Store           runtime.SessionStore
	modeMu          sync.Mutex
	engine          *permission.Engine
	agshExec        *workspace.AgshExec
	explicitNetwork *agsh.NetworkMode
	cwd             string
	close           func() error
}

// Cwd returns the active workspace directory (empty when Workspace.DisableWorkspace is true).
func (h *Harness) Cwd() string {
	if h == nil {
		return ""
	}
	return h.cwd
}

// Run executes one agent turn on the session named by in.SessionID.
func (h *Harness) Run(ctx context.Context, in runtime.RunInput) (*runtime.RunResult, error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	return h.Session(in.SessionID).Run(ctx, in)
}

// RunText is a convenience wrapper for running a single text prompt on sessionID.
func (h *Harness) RunText(ctx context.Context, sessionID, text string) (*runtime.RunResult, error) {
	return h.Session(sessionID).RunText(ctx, text)
}

// ResumeSuspended continues a suspended session from its persisted checkpoint.
func (h *Harness) ResumeSuspended(ctx context.Context, in runtime.ResumeInput) (*runtime.RunResult, error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	return h.Session(in.SessionID).ResumeSuspended(ctx, in)
}

// Resume is a compatibility alias for ResumeSuspended.
func (h *Harness) Resume(ctx context.Context, in runtime.ResumeInput) (*runtime.RunResult, error) {
	return h.ResumeSuspended(ctx, in)
}

// SetPermissionMode updates the active restriction level across the Agent,
// backing permission.Engine, PathGuard, and agsh OS sandbox atomically.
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
	}

	if h.agshExec != nil {
		allowWrite := parsed != permission.ModeReadOnly
		nextNet := agsh.NetworkAll
		if !allowWrite {
			nextNet = agsh.NetworkNone
		} else if h.explicitNetwork != nil {
			nextNet = *h.explicitNetwork
		}
		h.agshExec.SetAllowWrite(allowWrite)
		h.agshExec.SetNetworkMode(nextNet)
	}
	return nil
}

// SetAsyncCompaction enables or disables post-run background pre-compaction.
func (h *Harness) SetAsyncCompaction(enabled bool) {
	if h == nil || h.Agent == nil {
		return
	}
	h.Agent.SetAsyncCompaction(enabled)
}

// PermissionEngine returns the live *permission.Engine backing this Harness.
func (h *Harness) PermissionEngine() *permission.Engine {
	if h == nil {
		return nil
	}
	return h.engine
}

// ShellEnvironmentInfo returns a factual snapshot of the built-in agsh shell's
// sandbox capabilities, active boundaries, and any degradation warning.
func (h *Harness) ShellEnvironmentInfo() agsh.EnvironmentInfo {
	if h == nil || h.agshExec == nil {
		return agsh.EnvironmentInfo{}
	}
	return h.agshExec.EnvironmentInfo()
}

// Close releases registered Extension resources (such as MCP connections), shell
// resources, and any temporary workspace created by Open. Safe to call multiple times.
func (h *Harness) Close() error {
	if h == nil || h.close == nil {
		return nil
	}
	fn := h.close
	h.close = nil
	return fn()
}

// Open builds an Agent from resource-grouped host config and optional
// runtime.Extension modules (such as mcpclient.WithServers). It does not read
// ~/.config/axle or scan home skill directories, and performs no network
// model-list requests during startup.
func Open(ctx context.Context, cfg Config, extensions ...runtime.Extension) (*Harness, error) {
	if cfg.Permission.Rules != nil {
		if _, err := cfg.Permission.Rules.EffectiveMode(); err != nil {
			return nil, fmt.Errorf("axle: %w", err)
		}
	}
	effectiveReasoning := runtime.DefaultReasoning
	if cfg.Model.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(string(cfg.Model.Reasoning))
		if !ok {
			return nil, fmt.Errorf("axle: unknown reasoning effort %q (want none|low|medium|high|max)", cfg.Model.Reasoning)
		}
		effectiveReasoning = parsed
	}

	cwd, ephemeralCwd, err := resolveWorkspaceDir(cfg.Workspace)
	if err != nil {
		return nil, err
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

	sinks, broadcastSink := collectSinks(cfg.Sinks)

	reg := &extensionRegistrar{cwd: cwd, sink: broadcastSink}
	for _, ext := range extensions {
		if ext == nil {
			continue
		}
		if err := ext.Install(ctx, reg); err != nil {
			cleanupOnErr(reg.closers, nil)
			return nil, err
		}
	}

	prov, router, model, contextWindow := resolveLLMProviderAndModel(cfg.Model.LLMProvider, cfg.Model.Router, cfg.Model.Model)

	store, err := resolveSessionStore(cfg.Session)
	if err != nil {
		cleanupOnErr(reg.closers, nil)
		return nil, err
	}

	var skills []runtime.SkillSource
	for _, s := range cfg.Tools.Skills {
		if s != nil {
			skills = append(skills, s)
		}
	}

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
		toolTimeout:       resolveToolTimeout(cfg.Tools.Timeout),
	})
	if err != nil {
		cleanupOnErr(reg.closers, nil)
		return nil, err
	}

	tools := wsAssembly.tools
	if cfg.Tools.QuestionPrompter != nil {
		tools = append(tools, tool.NewAskUserTool(cfg.Tools.QuestionPrompter))
	}
	if len(cfg.Tools.Static) > 0 {
		tools = append(tools, cfg.Tools.Static...)
	}

	composer := buildPromptComposer(cfg.Prompt)
	opts := buildRuntimeOptions(cfg, prov, model, contextWindow, effectiveReasoning, cwd, ephemeralCwd, composer, store, tools, skills, reg.toolSources, sinks, wsAssembly.checker)

	ag, err := runtime.New(opts...)
	if err != nil {
		cleanupOnErr(reg.closers, wsAssembly.closeShell)
		return nil, err
	}

	closers := reg.closers
	closeShell := wsAssembly.closeShell
	return &Harness{
		Agent:           ag,
		Router:          router,
		Store:           store,
		engine:          wsAssembly.engine,
		agshExec:        wsAssembly.agshExec,
		explicitNetwork: wsAssembly.explicitNetwork,
		cwd:             cwd,
		close: func() error {
			var errs []error
			if err := ag.Close(); err != nil {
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
		},
	}, nil
}

type workspaceAssemblyParams struct {
	cwd               string
	disableWorkspace  bool
	extraWritableDirs []string
	readOnlyDirs      []string
	envSet            map[string]string
	skills            []runtime.SkillSource
	fs                workspace.FS
	exec              workspace.Exec
	shell             *ShellConfig
	permission        PermissionConfig
	toolTimeout       time.Duration
}

type workspaceAssembly struct {
	tools           []runtime.Tool
	engine          *permission.Engine
	checker         runtime.PermissionChecker
	explicitNetwork *agsh.NetworkMode
	agshExec        *workspace.AgshExec
	closeShell      func() error
}

// assembleWorkspace is the single workspace/permission/shell/FS assembly primitive
// shared by both axle.Open and axle.NewSubAgentTool.
func assembleWorkspace(ctx context.Context, p workspaceAssemblyParams) (workspaceAssembly, error) {
	var fc permission.Rules
	if p.permission.Rules != nil {
		fc = *p.permission.Rules
	}
	effectiveMode, err := fc.EffectiveMode()
	if err != nil {
		return workspaceAssembly{}, fmt.Errorf("axle permission: %w", err)
	}
	if fc.Mode == "" {
		fc.Mode = effectiveMode
	}

	var layered []runtime.PermissionChecker
	for _, pol := range p.permission.Checkers {
		if pol != nil {
			layered = append(layered, pol)
		}
	}

	if p.disableWorkspace {
		eng := permission.NewEngine(permission.EngineConfig{
			Mode:           effectiveMode,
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

	eng, err := fc.BuildEngineWithDirs(absCwd, roDirs, p.extraWritableDirs)
	if err != nil {
		return workspaceAssembly{}, fmt.Errorf("axle permission: %w", err)
	}
	eng.SetCheckers(layered)

	var explicitNet *agsh.NetworkMode
	if rawNet := strings.TrimSpace(fc.Sandbox.Network); rawNet != "" {
		if nm, ok := agsh.ParseNetworkMode(rawNet); ok {
			explicitNet = &nm
		}
	}

	var closeShell func() error
	var agExecRef *workspace.AgshExec
	bashExec := p.exec
	if bashExec == nil {
		rtCfg, err := fc.BuildShellConfig(absCwd, eng)
		if err != nil {
			return workspaceAssembly{}, fmt.Errorf("axle permission: %w", err)
		}
		if len(p.envSet) > 0 {
			merged := make(map[string]string, len(rtCfg.Env.Set)+len(p.envSet))
			for k, v := range rtCfg.Env.Set {
				merged[k] = v
			}
			for k, v := range p.envSet {
				merged[k] = v
			}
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
			agCfg.Builtins = p.shell.Builtins
			agCfg.BaseEnv = p.shell.BaseEnv
			agCfg.OutputLimit = p.shell.OutputLimit
			agCfg.ArtifactDir = p.shell.ArtifactDir
			agCfg.AuditLog = p.shell.AuditLog
			agCfg.Audit = p.shell.Audit
		}
		agExec, err := workspace.NewAgshExec(agCfg)
		if err != nil {
			return workspaceAssembly{}, fmt.Errorf("axle agsh: %w", err)
		}
		closeShell = agExec.Close
		agExecRef = agExec
		bashExec = agExec
	}

	var fs workspace.FS = p.fs
	if fs == nil {
		fs = workspace.NewLocalFS(absCwd, p.extraWritableDirs...).WithPathGuard(eng.PathGuard())
	}

	if p.exec != nil {
		eng.EnableShellPreflight()
	}
	return workspaceAssembly{
		tools:           tool.DefaultWorkspaceTools(fs, bashExec),
		engine:          eng,
		checker:         eng,
		explicitNetwork: explicitNet,
		agshExec:        agExecRef,
		closeShell:      closeShell,
	}, nil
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

func resolveWorkspaceDir(ws WorkspaceConfig) (cwd, ephemeral string, err error) {
	cwd = strings.TrimSpace(ws.Cwd)
	if !ws.DisableWorkspace && cwd == "" {
		tmp, err := os.MkdirTemp("", "axle-ws-*")
		if err != nil {
			return "", "", fmt.Errorf("axle temp workspace: %w", err)
		}
		if resolved, rerr := filepath.EvalSymlinks(tmp); rerr == nil {
			tmp = filepath.Clean(resolved)
		}
		return tmp, tmp, nil
	}
	return cwd, "", nil
}

func collectSinks(raw []runtime.EventSink) ([]runtime.EventSink, runtime.EventSink) {
	var sinks []runtime.EventSink
	for _, s := range raw {
		if s != nil {
			sinks = append(sinks, s)
		}
	}
	switch len(sinks) {
	case 0:
		return nil, nil
	case 1:
		return sinks, sinks[0]
	default:
		list := append([]runtime.EventSink(nil), sinks...)
		return sinks, runtime.EventSinkFunc(func(ev runtime.Event) {
			for _, s := range list {
				s.Emit(ev)
			}
		})
	}
}

func resolveSessionStore(cfg SessionConfig) (runtime.SessionStore, error) {
	if cfg.Store != nil {
		return cfg.Store, nil
	}
	if dir := strings.TrimSpace(cfg.Dir); dir != "" {
		jsonl, err := session.NewJSONLStore(dir)
		if err != nil {
			return nil, fmt.Errorf("axle session store: %w", err)
		}
		return jsonl, nil
	}
	return runtime.NewEphemeralSessionStore(), nil
}

func buildPromptComposer(cfg PromptConfig) runtime.PromptComposer {
	if cfg.Composer != nil {
		return cfg.Composer
	}
	return prompt.NewComposer()
}

func buildRuntimeOptions(
	cfg Config,
	prov runtime.LLMProvider,
	model string,
	contextWindow int,
	reasoning runtime.ReasoningEffort,
	cwd, ephemeralCwd string,
	composer runtime.PromptComposer,
	store runtime.SessionStore,
	tools []runtime.Tool,
	skills []runtime.SkillSource,
	extToolSources []runtime.ToolSource,
	sinks []runtime.EventSink,
	checker runtime.PermissionChecker,
) []runtime.Option {
	opts := []runtime.Option{
		runtime.WithLLMProvider(prov),
		runtime.WithModel(model),
		runtime.WithContextWindow(contextWindow),
		runtime.WithReasoning(reasoning),
		runtime.WithCwd(cwd),
		runtime.WithExtraWritableDirs(cfg.Workspace.ExtraWritableDirs...),
		runtime.WithReadOnlyDirs(cfg.Workspace.ReadOnlyDirs...),
		runtime.WithPromptComposer(composer),
		runtime.WithTools(tools...),
		runtime.WithCompactTrigger(session.ThresholdTrigger(0.80)),
		runtime.WithCompactor(&session.SummaryCompactor{}),
		runtime.WithSessionStore(store),
		runtime.WithToolSources(tool.NewRecallToolSource(store)),
		runtime.WithRunReminders(tool.NewRecallCueReminder()),
		runtime.WithPermissionChecker(checker),
	}
	if strings.TrimSpace(cfg.Prompt.Instructions) != "" {
		opts = append(opts, runtime.WithInstructions(cfg.Prompt.Instructions))
	} else {
		opts = append(opts, runtime.WithInstructions(prompt.DefaultBaseInstructions))
	}
	if cfg.Prompt.ProjectContext != nil {
		opts = append(opts, runtime.WithProjectContext(cfg.Prompt.ProjectContext))
	} else if !cfg.Workspace.DisableWorkspace && ephemeralCwd == "" && cwd != "" {
		opts = append(opts, runtime.WithProjectContext(prompt.ProjectContextSource()))
	}
	if len(skills) > 0 {
		opts = append(opts,
			runtime.WithSkillSources(skills...),
			runtime.WithToolSources(skill.NewToolSource(skills...)),
		)
	}
	if len(cfg.Tools.Sources) > 0 {
		opts = append(opts, runtime.WithToolSources(cfg.Tools.Sources...))
	}
	if len(extToolSources) > 0 {
		opts = append(opts, runtime.WithToolSources(extToolSources...))
	}
	if len(cfg.Tools.Interceptors) > 0 {
		opts = append(opts, runtime.WithToolInterceptors(cfg.Tools.Interceptors...))
	}
	if cfg.Tools.MaxConcurrency > 0 {
		opts = append(opts, runtime.WithMaxToolConcurrency(cfg.Tools.MaxConcurrency))
	}
	if cfg.Tools.Timeout != 0 {
		opts = append(opts, runtime.WithToolTimeout(cfg.Tools.Timeout))
	}
	if len(cfg.Model.Interceptors) > 0 {
		opts = append(opts, runtime.WithModelInterceptors(cfg.Model.Interceptors...))
	}
	if cfg.Model.Retry != nil {
		opts = append(opts, runtime.WithRetryPolicy(cfg.Model.Retry))
	}
	if len(cfg.Prompt.RunReminders) > 0 {
		opts = append(opts, runtime.WithRunReminders(cfg.Prompt.RunReminders...))
	}
	if len(cfg.Prompt.StepReminders) > 0 {
		opts = append(opts, runtime.WithStepReminders(cfg.Prompt.StepReminders...))
	}
	if cfg.Permission.Approver != nil {
		opts = append(opts, runtime.WithApprover(cfg.Permission.Approver))
	}
	if len(cfg.Stop.StopConditions) > 0 {
		opts = append(opts, runtime.WithExclusiveStopConditions(cfg.Stop.StopConditions...))
	}
	if cfg.Session.Compactor != nil {
		opts = append(opts, runtime.WithCompactor(cfg.Session.Compactor))
	}
	if cfg.Session.CompactTrigger != nil {
		opts = append(opts, runtime.WithCompactTrigger(cfg.Session.CompactTrigger))
	}
	if len(sinks) > 0 {
		opts = append(opts, runtime.WithEventSinks(sinks...))
	}
	return opts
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
