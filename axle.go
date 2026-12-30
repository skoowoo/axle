// Package axle is the Go SDK assembly backbone for embedding the Axle AI Agent Harness.
//
// Use axle.Open for turnkey assembly with safe defaults; the returned *axle.Harness
// embeds *runtime.Agent directly alongside managed host resources (Router, Store,
// Workspace, PermissionEngine, Shell, Extensions). Import subsystem packages directly
// for domain configuration and extensions (llmprovider, tool, tool/dispatch,
// tool/builtin, session, session/store, session/compact, policy, prompt,
// permission, skill, workspace, observe, mcpclient), and runtime for kernel
// contracts, events, and bare-metal runtime.New assembly.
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
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/tool/dispatch"
	"github.com/skoowoo/axle/workspace"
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
	Sinks      []runtime.EventSink // lifecycle event subscribers
}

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
	Instructions   string                      // replaces prompt.DefaultBaseInstructions when non-empty
	RunReminders   []runtime.Reminder          // run-wide ephemeral <system-reminder> providers
	StepReminders  []runtime.Reminder          // single-step transient <system-reminder> providers
	Composer       runtime.PromptComposer      // overrides default prompt.NewComposer(...)
	ProjectContext prompt.ProjectContextSource // nil auto-loads AGENTS.md; prompt.NoProjectContext() disables
}

// ToolsConfig configures Go tools, dynamic tool sources, dispatcher, and tool middleware.
type ToolsConfig struct {
	Static         []runtime.Tool            // static Go tools (same name overrides built-ins)
	Sources        []runtime.ToolSource      // step-dynamic ToolSources
	Dispatcher     runtime.ToolDispatcher    // overrides default dispatch.New()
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
// a non-empty Chain is the complete policy chain—use policy.WithGuards(...) to customize
// guards while keeping WrapUp and Notices.
type PolicyConfig struct {
	Chain []runtime.LoopPolicy
}

// SessionConfig configures conversation persistence and context-window compaction.
// Leaving Session at its zero value keeps sessions in memory with automatic compaction and recall.
type SessionConfig struct {
	Dir             string                // local JSONL + blobs/ storage directory (ignored if Store is set)
	Store           runtime.SessionStore  // custom SessionStore backend (optional session.BlobReader / session.Forker / session.HistoryReader)
	Engine          runtime.SessionEngine // custom SessionEngine (overrides default session/compact engine)
	AsyncCompaction bool                  // enables post-run background pre-compaction when true (recommended for long-lived hosts)
}

// --- Harness & Entry Points ---

// Harness is an assembled *runtime.Agent paired with the host resources Open created.
// All execution and live-run control methods (Run, RunText, ResumeSuspended, Steer,
// FollowUp, IsRunning, Pending, CancelPending, SetAsyncCompaction) are promoted
// directly from the embedded *runtime.Agent; Close releases the Agent along with
// registered Extensions, shell resources, and any temporary workspace.
type Harness struct {
	*runtime.Agent
	Router          *llmprovider.Router
	Store           runtime.SessionStore
	modeMu          sync.Mutex
	engine          *permission.Engine
	shell           workspace.ShellController
	explicitNetwork *agsh.NetworkMode
	skills          []skill.Source
	cwd             string
	close           func() error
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

	store, sessionEng, err := resolveSession(cfg.Session)
	if err != nil {
		cleanupOnErr(reg.closers, nil)
		return nil, err
	}

	var skills []skill.Source
	for _, s := range cfg.Skills.Sources {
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
	if len(cfg.Tools.Static) > 0 {
		tools = append(tools, cfg.Tools.Static...)
	}

	composer := buildPromptComposer(cfg, cwd, ephemeralCwd, skills)
	opts := buildRuntimeOptions(cfg, prov, model, contextWindow, effectiveReasoning, cwd, composer, store, sessionEng, tools, skills, reg.toolSources, sinks, wsAssembly.checker)

	ag, err := runtime.New(opts...)
	if err != nil {
		cleanupOnErr(reg.closers, wsAssembly.closeShell)
		return nil, err
	}
	if cfg.Session.AsyncCompaction {
		ag.SetAsyncCompaction(true)
	}

	closers := reg.closers
	closeShell := wsAssembly.closeShell
	return &Harness{
		Agent:           ag,
		Router:          router,
		Store:           store,
		engine:          wsAssembly.engine,
		shell:           wsAssembly.shell,
		explicitNetwork: wsAssembly.explicitNetwork,
		skills:          skills,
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

// Cwd returns the active workspace directory (empty when Workspace.DisableWorkspace is true).
func (h *Harness) Cwd() string {
	if h == nil {
		return ""
	}
	return h.cwd
}

// Skills returns the deduplicated Agent Skills catalog configured on this Harness.
func (h *Harness) Skills(ctx context.Context) ([]skill.Meta, error) {
	if h == nil || len(h.skills) == 0 {
		return nil, nil
	}
	return skill.List(ctx, h.skills...)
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
	if h == nil || h.shell == nil {
		return agsh.EnvironmentInfo{}
	}
	return h.shell.EnvironmentInfo()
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

// MaybeRunTrampoline handles internal OS sandbox child trampoline re-exec when
// invoked by agsh (Linux Landlock). Call once at the very start of main().
func MaybeRunTrampoline() {
	agsh.MaybeRunTrampoline()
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
	var shellCtrl workspace.ShellController
	bashExec := p.exec
	if bashExec == nil {
		rtCfg, err := compileShellConfig(fc, absCwd, eng)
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

// compileShellConfig turns permission.Rules sandbox/env settings into an agsh.Config
// that reuses the permission Engine's PathGuard and Classifier. Binding lives here
// so permission adjudicates, workspace executes, and agsh sandboxes.
func compileShellConfig(fc permission.Rules, dir string, eng *permission.Engine) (agsh.Config, error) {
	readOnly := eng != nil && eng.IsReadOnly()

	backendName := strings.TrimSpace(fc.Sandbox.Backend)
	if backendName == "" {
		backendName = "auto"
	}
	sb, err := agsh.ResolveSandbox(backendName)
	if err != nil {
		return agsh.Config{}, err
	}

	netMode := agsh.NetworkAll
	if rawNet := strings.TrimSpace(fc.Sandbox.Network); rawNet != "" {
		nm, ok := agsh.ParseNetworkMode(rawNet)
		if !ok {
			return agsh.Config{}, fmt.Errorf("invalid sandbox.network %q (want all or none)", rawNet)
		}
		netMode = nm
	}
	if readOnly {
		netMode = agsh.NetworkNone
	}
	if strings.EqualFold(backendName, "strict") && netMode == agsh.NetworkNone && !sb.Capabilities().NetworkLimit {
		return agsh.Config{}, fmt.Errorf("strict sandbox with network=none requires kernel network isolation (%s)", sb.Capabilities().Detail)
	}

	cfg := agsh.Config{
		Dir:      dir,
		ReadOnly: readOnly,
		Env: agsh.EnvConfig{
			NonInteractive: true,
			DenySensitive:  true,
			Allow:          fc.Env.Allow,
			Deny:           fc.Env.Deny,
		},
		Sandbox: agsh.SandboxConfig{
			Backend:       sb,
			Network:       netMode,
			IsolateWrites: fc.Sandbox.IsolateWrites,
		},
	}
	if eng != nil {
		cfg.PathGuard = eng.PathGuard()
		cfg.Classifier = eng.Classifier()
	}
	return cfg, nil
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

func resolveSession(cfg SessionConfig) (runtime.SessionStore, runtime.SessionEngine, error) {
	if cfg.Store != nil {
		eng := cfg.Engine
		if eng == nil {
			eng = compact.DefaultEngine()
		}
		return cfg.Store, eng, nil
	}
	bundle, err := session.Open(strings.TrimSpace(cfg.Dir), nil)
	if err != nil {
		return nil, nil, fmt.Errorf("axle session store: %w", err)
	}
	eng := cfg.Engine
	if eng == nil {
		eng = bundle.Engine
	}
	return bundle.Store, eng, nil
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
		Skills:             skills,
		MaxToolConcurrency: maxConc,
	})
}

func buildRuntimeOptions(
	cfg Config,
	prov runtime.LLMProvider,
	model string,
	contextWindow int,
	reasoning runtime.ReasoningEffort,
	cwd string,
	composer runtime.PromptComposer,
	store runtime.SessionStore,
	sessionEng runtime.SessionEngine,
	tools []runtime.Tool,
	skills []skill.Source,
	extToolSources []runtime.ToolSource,
	sinks []runtime.EventSink,
	checker runtime.PermissionChecker,
) []runtime.Option {
	dispatcher := cfg.Tools.Dispatcher
	if dispatcher == nil {
		dispatcher = dispatch.New()
	}

	policies := cfg.Policies.Chain
	if len(policies) == 0 {
		policies = policy.DefaultPolicies()
	}

	opts := []runtime.Option{
		runtime.WithLLMProvider(prov),
		runtime.WithModel(model),
		runtime.WithContextWindow(contextWindow),
		runtime.WithReasoning(reasoning),
		runtime.WithSessionMeta(runtime.SessionMeta{Cwd: cwd, Model: model}),
		runtime.WithPromptComposer(composer),
		runtime.WithToolDispatcher(dispatcher),
		runtime.WithLoopPolicies(policies...),
		runtime.WithTools(tools...),
		runtime.WithSessionEngine(sessionEng),
		runtime.WithSessionStore(store),
		runtime.WithToolSources(session.NewRecallToolSource(store)),
		runtime.WithRunReminders(session.NewRecallCueReminder()),
		runtime.WithPermissionChecker(checker),
	}
	if !cfg.Workspace.DisableWorkspace && (cwd != "" || len(cfg.Workspace.ExtraWritableDirs) > 0 || len(cfg.Workspace.ReadOnlyDirs) > 0) {
		opts = append(opts, runtime.WithToolInterceptors(parentWorkspaceInterceptor(parentWorkspace{
			cwd:               cwd,
			extraWritableDirs: cfg.Workspace.ExtraWritableDirs,
			readOnlyDirs:      cfg.Workspace.ReadOnlyDirs,
		})))
	}
	if len(skills) > 0 {
		opts = append(opts, runtime.WithToolSources(skill.NewToolSource(skills...)))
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
	if len(sinks) > 0 {
		opts = append(opts, runtime.WithEventSinks(sinks...))
	}
	return opts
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
