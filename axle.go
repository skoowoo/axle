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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

// ModelConfig configures model selection, providers/routing, and model-call middleware.
type ModelConfig struct {
	Name         string             // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	Provider     Provider           // custom Provider or shared *axle.Router (takes precedence over Router)
	Router       RouterConfig       // built-in multi-provider config (call .WithEnv() to read env vars)
	Reasoning    ReasoningEffort    // none | low | medium (default) | high | max
	Interceptors []ModelInterceptor // middleware wrapping Provider.Stream
	Retry        RetryPolicy        // custom retry/backoff policy
}

// PromptConfig configures static instructions, cache-friendly reminders, and prompt composition.
type PromptConfig struct {
	Instructions          string               // replaces prompt.DefaultBaseInstructions when non-empty
	Sections              []string             // additional cache-stable static sections appended to StaticPrefix
	RunReminders          []RunReminder        // run-wide ephemeral <system-reminder> providers
	StepReminders         []StepReminder       // single-step transient <system-reminder> providers
	Composer              PromptComposer       // overrides default prompt.NewComposer()
	ProjectContext        ProjectContextSource // overrides default AGENTS.md loader
	DisableProjectContext bool                 // disables automatic project context loading
}

// ToolsConfig configures Go tools, dynamic tool sources, skills, and tool middleware.
type ToolsConfig struct {
	Static           []Tool            // static Go tools via NewFuncTool/NewTypedTool (same name overrides built-ins)
	Sources          []ToolSource      // step-dynamic ToolSources (supports ToolSourceFunc)
	Interceptors     []ToolInterceptor // middleware wrapping Tool.Execute
	Truncator        OutputTruncator   // custom per-tool output truncation
	Skills           []SkillSource     // lazy-loaded Agent Skills (e.g. skill.NewDirSource, NewFSSource, NewStaticSource)
	QuestionPrompter QuestionPrompter  // when set, enables the built-in ask_user tool
	MaxConcurrency   int               // max concurrent read-only tool calls per step (default 8)
	Timeout          time.Duration     // per-tool execution timeout (default 5m)
}

// WorkspaceConfig configures the workspace directory, filesystem, and shell execution (agsh).
// Leaving Workspace at its zero value creates an isolated temporary workspace cleaned up on Close().
type WorkspaceConfig struct {
	Cwd               string                          // mounted directory (empty = isolated temp workspace cleaned up on Close)
	Disable           bool                            // disables workspace, temp dir creation, and all built-in file/shell tools
	ExtraWritableDirs []string                        // additional writable directories beyond Cwd
	ReadOnlyDirs      []string                        // additional read-only directories (skill dirs are auto-added)
	FS                workspace.FS                    // overrides default workspace.LocalFS
	WrapFS            func(workspace.FS) workspace.FS // wraps the active FS (e.g. workspace.DenyDirs)
	Exec              workspace.Exec                  // overrides default agsh shell executor
	Shell             *workspace.AgshConfig           // fine-grained agsh policy, Builtins, Rules, PathRules, Audit, SandboxBackend
}

// SafetyConfig configures permissions, approvals, and execution budgets.
type SafetyConfig struct {
	Mode           PermissionMode     // readonly | supervised | standard (default 8/10 baseline) | permissive
	Policies       []PermissionPolicy // layered ahead of Mode/agsh policy; return PermissionPass to fall through (preserved across SetPermissionMode)
	Policy         PermissionPolicy   // full replacement for Mode/agsh PermissionPolicy (overrides Mode and Policies)
	Approver       Approver           // sync/async approval handler (nil fails closed on Ask; use SuspendApprover for async)
	StopConditions []StopCondition    // custom run termination guards (e.g. axle.MaxDuration)
	MaxSteps       int                // per-run step cap (default 64)
	MaxTotalTokens int                // cumulative per-run token cap (includes sub-agent rollup)
	DoomLoopLimit  int                // consecutive identical tool-failure cutoff (default 3)
}

// SessionConfig configures conversation persistence and context compaction.
// Leaving Session at its zero value keeps sessions in memory with automatic L1/L2/L3 compaction.
type SessionConfig struct {
	Dir            string         // local JSONL + blobs/ storage directory (ignored if Store is set)
	Store          SessionStore   // custom SessionStore backend (optional BlobReader / SessionForker)
	Compactor      Compactor      // overrides default session.SummaryCompactor
	CompactTrigger CompactTrigger // overrides default session.ThresholdTrigger(0.80)
	HistoryView    HistoryView    // overrides default history projection
	TokenEstimator TokenEstimator // overrides default token estimator
}

// Config assembles an Axle Harness by domain resource.
//
// Zero-value fields pick safe, embed-friendly defaults: an isolated temporary
// workspace cleaned up on Close(), ModeStandard (8/10) guardrails, in-memory
// sessions with L1/L2/L3 compaction, and zero implicit ~/.config/axle reads.
type Config struct {
	Model     ModelConfig
	Prompt    PromptConfig
	Tools     ToolsConfig
	Workspace WorkspaceConfig
	Safety    SafetyConfig
	Session   SessionConfig
	Sinks     []EventSink // lifecycle event subscribers
}

// OpenContext is passed to optional axle.Option hooks (such as mcpclient.WithServers)
// during Open to attach dynamic ToolSources and lifecycle cleanup without pulling
// optional dependencies into the root axle package.
type OpenContext struct {
	cwd         string
	sink        EventSink
	toolSources []ToolSource
	closers     []func() error
}

// Cwd returns the resolved workspace directory (empty when Workspace.Disable is true).
func (oc *OpenContext) Cwd() string { return oc.cwd }

// Sink returns the Harness's configured EventSink (or nil).
func (oc *OpenContext) Sink() EventSink { return oc.sink }

// AddToolSources registers dynamic ToolSources with the Agent.
func (oc *OpenContext) AddToolSources(sources ...ToolSource) {
	for _, s := range sources {
		if s != nil {
			oc.toolSources = append(oc.toolSources, s)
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

// Option attaches optional external modules (such as mcpclient.WithServers) to
// Open with automatic cleanup on Harness.Close().
type Option func(context.Context, *OpenContext) error

// Harness is an assembled Agent plus the resources Open created.
type Harness struct {
	// Agent is the underlying low-level runtime kernel exposed as an escape hatch.
	// Prefer Harness / Session methods for normal usage; in particular, change
	// permission levels via h.SetPermissionMode rather than Agent.SetPermissionPolicy
	// so the backing permission.Engine and OS sandbox stay synchronized.
	Agent           *Agent
	Router          *Router
	Store           SessionStore
	agsh            *workspace.AgshExec
	cwd             string
	delegateShell   bool
	preFlightBash   bool
	layeredPolicies []PermissionPolicy
	close           func() error
}

// Cwd returns the active workspace directory (empty when Workspace.Disable is true).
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
	applyPolicy := func(base PermissionPolicy) {
		h.Agent.SetPermissionPolicy(composeLayeredPolicy(h.layeredPolicies, base))
	}
	if h.agsh != nil {
		if h.delegateShell {
			if err := h.agsh.ApplyMode(parsed); err != nil {
				return err
			}
			applyPolicy(h.agsh.Policy())
			return nil
		}
		if h.preFlightBash {
			if err := h.agsh.ApplyMode(parsed); err != nil {
				return err
			}
			applyPolicy(h.agsh.Policy().PreFlightPolicy())
			return nil
		}
		if parsed == permission.ModeReadOnly {
			if err := h.agsh.ApplyMode(permission.ModeReadOnly); err != nil {
				return err
			}
		} else {
			if err := h.agsh.ApplyMode(permission.ModePermissive); err != nil {
				return err
			}
		}
	}
	applyPolicy(permission.NewModePolicy(parsed))
	return nil
}

// PolicyEngine returns the live mutable *permission.Engine backing this Harness
// (nil when workspace/bash is disabled or a custom Exec is injected).
func (h *Harness) PolicyEngine() *permission.Engine {
	if h == nil || h.agsh == nil {
		return nil
	}
	return h.agsh.Policy()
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

// Open builds an Agent from resource-grouped host config and optional external
// modules (such as mcpclient.WithServers). It does not read ~/.config/axle or
// scan home skill directories, and performs no network model-list requests
// during startup.
func Open(ctx context.Context, cfg Config, openOpts ...Option) (*Harness, error) {
	ws := cfg.Workspace

	// Validate Safety.Mode and Model.Reasoning up front before creating resources.
	effectiveLevel := permission.ModeStandard
	if cfg.Safety.Mode != "" {
		parsed, ok := permission.ParseMode(string(cfg.Safety.Mode))
		if !ok {
			return nil, fmt.Errorf("axle: unknown permission mode %q (want readonly|supervised|standard|permissive)", cfg.Safety.Mode)
		}
		effectiveLevel = parsed
	}
	effectiveReasoning := runtime.DefaultReasoning
	if cfg.Model.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(string(cfg.Model.Reasoning))
		if !ok {
			return nil, fmt.Errorf("axle: unknown reasoning effort %q (want none|low|medium|high|max)", cfg.Model.Reasoning)
		}
		effectiveReasoning = parsed
	}

	var ephemeralCwd string
	cwd := strings.TrimSpace(ws.Cwd)
	if !ws.Disable && cwd == "" {
		tmp, err := os.MkdirTemp("", "axle-ws-*")
		if err != nil {
			return nil, fmt.Errorf("axle temp workspace: %w", err)
		}
		if resolved, rerr := filepath.EvalSymlinks(tmp); rerr == nil {
			tmp = filepath.Clean(resolved)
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

	var sinks []EventSink
	for _, s := range cfg.Sinks {
		if s != nil {
			sinks = append(sinks, s)
		}
	}
	var broadcastSink EventSink
	switch len(sinks) {
	case 1:
		broadcastSink = sinks[0]
	default:
		if len(sinks) > 1 {
			list := append([]EventSink(nil), sinks...)
			broadcastSink = EventSinkFunc(func(ev Event) {
				for _, s := range list {
					s.Emit(ev)
				}
			})
		}
	}

	openCtx := &OpenContext{
		cwd:  cwd,
		sink: broadcastSink,
	}
	for _, opt := range openOpts {
		if opt == nil {
			continue
		}
		if err := opt(ctx, openCtx); err != nil {
			cleanupOnErr(openCtx.closers, nil)
			return nil, err
		}
	}

	prov, router, model, contextWindow := resolveProviderAndModel(cfg.Model.Provider, cfg.Model.Router, cfg.Model.Name)

	store := cfg.Session.Store
	if store == nil && strings.TrimSpace(cfg.Session.Dir) != "" {
		jsonl, err := session.NewJSONLStore(cfg.Session.Dir)
		if err != nil {
			cleanupOnErr(openCtx.closers, nil)
			return nil, fmt.Errorf("axle session store: %w", err)
		}
		store = jsonl
	}
	if store == nil {
		store = session.NewMemoryStore()
	}

	var skills []runtime.SkillSource
	for _, s := range cfg.Tools.Skills {
		if s != nil {
			skills = append(skills, s)
		}
	}

	// Delegate shell policy and post-expansion approval directly to agsh whenever
	// we own the built-in agsh executor and are not running under asynchronous
	// SuspendApprover or a full-replacement Safety.Policy.
	isSuspend := runtime.IsSuspendApprover(cfg.Safety.Approver)
	delegateShellToAgsh := !ws.Disable &&
		ws.Exec == nil && cfg.Safety.Policy == nil && !isSuspend
	preFlightBashViaAgsh := !ws.Disable &&
		ws.Exec == nil && cfg.Safety.Policy == nil && isSuspend

	// Resolve declarative permission.FileConfig in precedence order:
	//   Workspace.Shell.FileConfig > Safety.Mode preset (defaults to standard 8/10 baseline).
	var effectiveShellFC *permission.FileConfig
	if ws.Shell != nil && ws.Shell.FileConfig != nil {
		cp := *ws.Shell.FileConfig
		effectiveShellFC = &cp
	} else if !ws.Disable && (ws.Shell == nil || (ws.Shell.Mode == "" && !ws.Shell.ReadOnly)) {
		preset, _ := permission.Preset(effectiveLevel)
		if !delegateShellToAgsh && !preFlightBashViaAgsh {
			// When a full-replacement Safety.Policy gates bash pre-flight, keep
			// agsh's red-line denies, PathGuard, and OS sandbox active without
			// double-prompting inside agsh.
			preset.Command.Default = string(runtime.PermissionAllow)
			preset.Path.DefaultWrite = string(runtime.PermissionAllow)
			preset.Command.Ask = nil
			preset.Command.AskCategories = nil
		}
		effectiveShellFC = &preset
	}

	rwDirs := append([]string(nil), ws.ExtraWritableDirs...)
	var roDirs []string
	var tools []runtime.Tool
	var closeShell func() error
	var agExecRef *workspace.AgshExec

	if !ws.Disable {
		roDirs = append([]string(nil), ws.ReadOnlyDirs...)
		for _, src := range skills {
			roDirs = append(roDirs, skillDirsFromSource(ctx, src)...)
		}

		bashExec := ws.Exec
		if bashExec == nil {
			agCfg := buildAgshConfig(cfg, ws, effectiveShellFC, effectiveLevel, cwd, roDirs, rwDirs, delegateShellToAgsh, preFlightBashViaAgsh)
			agExec, err := workspace.NewAgshExec(agCfg)
			if err != nil {
				cleanupOnErr(openCtx.closers, nil)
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
	if cfg.Tools.QuestionPrompter != nil {
		tools = append(tools, tool.NewAskUserTool(cfg.Tools.QuestionPrompter))
	}
	if len(cfg.Tools.Static) > 0 {
		tools = append(tools, cfg.Tools.Static...)
	}

	composer := cfg.Prompt.Composer
	if composer == nil {
		composer = prompt.NewComposer()
	}
	var extraSections []string
	for _, sec := range cfg.Prompt.Sections {
		if trimmed := strings.TrimSpace(sec); trimmed != "" {
			extraSections = append(extraSections, trimmed)
		}
	}
	if len(extraSections) > 0 {
		baseComposer := composer
		extra := strings.Join(extraSections, "\n\n")
		composer = runtime.PromptComposerFunc(func(ctx context.Context, state runtime.PromptState) (runtime.SystemPrompt, error) {
			sp, err := baseComposer.Compose(ctx, state)
			if err != nil {
				return sp, err
			}
			if strings.TrimSpace(sp.StaticPrefix) == "" {
				sp.StaticPrefix = extra
			} else {
				sp.StaticPrefix = strings.TrimSpace(sp.StaticPrefix) + "\n\n" + extra
			}
			return sp, nil
		})
	}

	opts := []runtime.Option{
		runtime.WithProvider(prov),
		runtime.WithModel(model),
		runtime.WithContextWindow(contextWindow),
		runtime.WithReasoning(effectiveReasoning),
		runtime.WithCwd(cwd),
		runtime.WithExtraWritableDirs(rwDirs...),
		runtime.WithPromptComposer(composer),
		runtime.WithTools(tools...),
		runtime.WithCompactTrigger(session.ThresholdTrigger(0.80)),
		runtime.WithCompactor(&session.SummaryCompactor{}),
		runtime.WithSessionStore(store),
		runtime.WithToolSources(session.NewRecallToolSource(store)),
	}
	if strings.TrimSpace(cfg.Prompt.Instructions) != "" {
		opts = append(opts, runtime.WithInstructions(cfg.Prompt.Instructions))
	} else {
		opts = append(opts, runtime.WithInstructions(prompt.DefaultBaseInstructions))
	}
	if cfg.Prompt.DisableProjectContext {
		opts = append(opts, runtime.WithProjectContext(nil))
	} else if cfg.Prompt.ProjectContext != nil {
		opts = append(opts, runtime.WithProjectContext(cfg.Prompt.ProjectContext))
	} else if !ws.Disable && ephemeralCwd == "" && cwd != "" {
		opts = append(opts, runtime.WithProjectContext(workspace.ProjectContextSource()))
	}

	var layeredPolicies []PermissionPolicy
	for _, p := range cfg.Safety.Policies {
		if p != nil {
			layeredPolicies = append(layeredPolicies, p)
		}
	}
	if cfg.Safety.Policy != nil {
		opts = append(opts, runtime.WithPermissionPolicy(cfg.Safety.Policy))
		layeredPolicies = nil
	} else {
		var basePolicy PermissionPolicy
		if delegateShellToAgsh && agExecRef != nil {
			basePolicy = agExecRef.Policy()
		} else if preFlightBashViaAgsh && agExecRef != nil {
			basePolicy = agExecRef.Policy().PreFlightPolicy()
		} else {
			basePolicy = permission.NewModePolicy(effectiveLevel)
		}
		opts = append(opts, runtime.WithPermissionPolicy(composeLayeredPolicy(layeredPolicies, basePolicy)))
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
	if len(openCtx.toolSources) > 0 {
		opts = append(opts, runtime.WithToolSources(openCtx.toolSources...))
	}
	if len(cfg.Tools.Interceptors) > 0 {
		opts = append(opts, runtime.WithToolInterceptors(cfg.Tools.Interceptors...))
	}
	if cfg.Tools.Truncator != nil {
		opts = append(opts, runtime.WithOutputTruncator(cfg.Tools.Truncator))
	}
	if cfg.Tools.MaxConcurrency > 0 {
		opts = append(opts, runtime.WithMaxToolConcurrency(cfg.Tools.MaxConcurrency))
	}
	if cfg.Tools.Timeout > 0 {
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
	if cfg.Safety.Approver != nil {
		opts = append(opts, runtime.WithApprover(cfg.Safety.Approver))
	}
	if len(cfg.Safety.StopConditions) > 0 {
		opts = append(opts, runtime.WithStopConditions(cfg.Safety.StopConditions...))
	}
	if cfg.Safety.MaxSteps > 0 {
		opts = append(opts, runtime.WithMaxSteps(cfg.Safety.MaxSteps))
	}
	if cfg.Safety.MaxTotalTokens > 0 {
		opts = append(opts, runtime.WithMaxTotalTokens(cfg.Safety.MaxTotalTokens))
	}
	if cfg.Safety.DoomLoopLimit > 0 {
		opts = append(opts, runtime.WithDoomLoopLimit(cfg.Safety.DoomLoopLimit))
	}
	if cfg.Session.Compactor != nil {
		opts = append(opts, runtime.WithCompactor(cfg.Session.Compactor))
	}
	if cfg.Session.CompactTrigger != nil {
		opts = append(opts, runtime.WithCompactTrigger(cfg.Session.CompactTrigger))
	}
	if cfg.Session.HistoryView != nil {
		opts = append(opts, runtime.WithHistoryView(cfg.Session.HistoryView))
	}
	if cfg.Session.TokenEstimator != nil {
		opts = append(opts, runtime.WithTokenEstimator(cfg.Session.TokenEstimator))
	}
	if len(sinks) > 0 {
		opts = append(opts, runtime.WithEventSinks(sinks...))
	}

	ag, err := runtime.New(opts...)
	if err != nil {
		cleanupOnErr(openCtx.closers, closeShell)
		return nil, err
	}

	closers := openCtx.closers
	return &Harness{
		Agent:           ag,
		Router:          router,
		Store:           store,
		agsh:            agExecRef,
		cwd:             cwd,
		delegateShell:   delegateShellToAgsh,
		preFlightBash:   preFlightBashViaAgsh,
		layeredPolicies: layeredPolicies,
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

func composeLayeredPolicy(layers []PermissionPolicy, base PermissionPolicy) PermissionPolicy {
	if len(layers) == 0 {
		return base
	}
	chain := make([]PermissionPolicy, 0, len(layers)+1)
	chain = append(chain, layers...)
	chain = append(chain, base)
	return runtime.ComposePermissionPolicies(chain...)
}

func resolveProviderAndModel(prov Provider, routerCfg RouterConfig, modelName string) (Provider, *provider.Router, string, int) {
	var router *provider.Router
	if prov == nil {
		router = provider.BuildRouter(routerCfg)
		prov = router
	} else if r, ok := prov.(*provider.Router); ok {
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
	contextWindow := 200_000
	if router != nil && model != "" {
		// Static preset lookup (zero network latency on startup).
		if info, ok := router.LookupPresetModel(model); ok && info.ContextWindow > 0 {
			contextWindow = info.ContextWindow
		}
	}
	return prov, router, model, contextWindow
}

func buildAgshConfig(
	cfg Config,
	ws WorkspaceConfig,
	effectiveShellFC *permission.FileConfig,
	effectiveLevel permission.Mode,
	cwd string,
	roDirs []string,
	rwDirs []string,
	delegateShellToAgsh bool,
	preFlightBashViaAgsh bool,
) workspace.AgshConfig {
	var agCfg workspace.AgshConfig
	if ws.Shell != nil {
		agCfg = *ws.Shell
	}
	if agCfg.FileConfig == nil && effectiveShellFC != nil {
		agCfg.FileConfig = effectiveShellFC
	}
	if agCfg.Mode == "" && cfg.Safety.Mode != "" && (delegateShellToAgsh || preFlightBashViaAgsh) {
		agCfg.Mode = effectiveLevel
	}
	if strings.TrimSpace(agCfg.DefaultCwd) == "" {
		agCfg.DefaultCwd = cwd
	}
	if len(roDirs) > 0 {
		agCfg.ExtraReadableDirs = append(append([]string(nil), agCfg.ExtraReadableDirs...), roDirs...)
	}
	if len(rwDirs) > 0 {
		agCfg.ExtraWritableDirs = append(append([]string(nil), agCfg.ExtraWritableDirs...), rwDirs...)
	}
	// Pass Axle's unified runtime.Approver directly to shell hooks (zero bridge needed!).
	if (delegateShellToAgsh || runtime.IsSuspendApprover(cfg.Safety.Approver)) && agCfg.Approver == nil {
		agCfg.Approver = cfg.Safety.Approver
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
