// Package harness assembles a ready-to-run Agent for host applications.
// Hosts supply provider, skills, tools, session storage, and instructions.
// Standalone CLI defaults such as ~/.config/axle and home skill directories
// stay in the CLI reference host.
package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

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
type Config struct {
	// Model & Provider
	Model     string                // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	Provider  runtime.Provider      // custom Provider/Router (takes precedence over Router)
	Router    provider.RouterConfig // built-in multi-provider configuration
	Reasoning runtime.ReasoningEffort

	// Instructions & Capabilities
	Instructions string                   // replaces prompt.DefaultBaseInstructions when non-empty
	Tools        []runtime.Tool           // custom Go tools (same name overrides built-in tools)
	Skills       []runtime.SkillSource    // lazy-loaded Agent Skills
	MCPServers   []mcpclient.ServerConfig // in-memory MCP servers
	MCPOptions   mcpclient.ConnectOptions

	// Workspace
	//   - Cwd set: mounts Cwd with built-in workspace tools and agsh sandbox (kept on Close).
	//   - Cwd empty (default): creates an isolated temporary workspace cleaned up on Close().
	//   - DisableWorkspace: true: disables workspace tools, agsh, and temp directory creation.
	Cwd              string
	DisableWorkspace bool
	Workspace        *WorkspaceConfig

	// Session, Permission & Interaction
	SessionDir       string                   // on-disk JSONL session directory (ignored when SessionStore is set)
	SessionStore     runtime.SessionStore     // custom session store (defaults to in-memory)
	PermissionMode   permission.Mode          // restriction level: readonly|supervised|standard (default)|permissive
	PermissionPolicy runtime.PermissionPolicy // takes precedence over PermissionMode and Workspace.Shell
	Approver         runtime.Approver         // orthogonal approval handler: nil fails closed on Ask, non-nil prompts/suspends
	QuestionPrompter tool.QuestionPrompter    // when set, enables the built-in ask_user tool
	Sink             runtime.EventSink

	// AgentOptions are appended after Open's defaults, allowing callers to override or extend
	// any low-level runtime.Option (e.g. WithContextSources, WithCompactor, WithStopConditions,
	// WithToolInterceptors) without abandoning harness.Open.
	AgentOptions []runtime.Option
}

// Harness is an assembled Agent plus the resources Open created.
type Harness struct {
	Agent         *runtime.Agent
	Router        *provider.Router
	Store         runtime.SessionStore
	MCP           *mcpclient.Manager
	agsh          *workspace.AgshExec
	cwd           string
	shellFC       *agsh.FileConfig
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
func (h *Harness) Run(ctx context.Context, in runtime.RunInput) (*runtime.RunResult, error) {
	if h == nil || h.Agent == nil {
		return nil, errors.New("axle: harness is not initialized")
	}
	return h.Agent.Run(ctx, in)
}

// RunText is a convenience wrapper for running a single text prompt on sessionID.
func (h *Harness) RunText(ctx context.Context, sessionID, text string) (*runtime.RunResult, error) {
	return h.Run(ctx, runtime.RunInput{
		SessionID: sessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(text)},
	})
}

// SetPermissionMode updates the active restriction level (readonly / supervised /
// standard / permissive) across both the Agent's PermissionPolicy/prompt hint
// and the backing agsh engine + OS sandbox network posture (preserving custom
// rules, session approvals, and PathGuard boundaries).
func (h *Harness) SetPermissionMode(mode permission.Mode) error {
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
			h.Agent.SetPermissionModeHint(string(parsed))
			return nil
		}
		if parsed == permission.ModeReadOnly {
			_ = h.agsh.ApplyMode(permission.ModeReadOnly)
		} else {
			_ = h.agsh.ApplyMode(permission.ModePermissive)
		}
	}
	h.Agent.SetPermissionPolicy(permission.NewModePolicy(parsed))
	h.Agent.SetPermissionModeHint(string(parsed))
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

// Close releases MCP connections, shell resources, and any temporary workspace
// created by Open. It is safe to call multiple times.
func (h *Harness) Close() error {
	if h == nil || h.close == nil {
		return nil
	}
	fn := h.close
	h.close = nil
	return fn()
}

// Open builds an Agent from host-supplied config. It does not read
// ~/.config/axle or scan home skill directories, and performs no network
// model-list requests during startup.
func Open(ctx context.Context, cfg Config) (*Harness, error) {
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

	cleanupOnErr := func(mcpMgr *mcpclient.Manager, closeShell func() error) {
		if mcpMgr != nil {
			mcpMgr.Close()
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
	var tools []runtime.Tool
	var closeShell func() error
	var agExecRef *workspace.AgshExec

	if !cfg.DisableWorkspace {
		roDirs := append([]string(nil), ws.ReadOnlyDirs...)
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
		runtime.WithReasoning(cfg.Reasoning),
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

	hasTools := len(tools) > 0 || len(skills) > 0 || len(cfg.MCPServers) > 0
	if cfg.PermissionPolicy != nil {
		opts = append(opts, runtime.WithPermissionPolicy(cfg.PermissionPolicy))
		if cfg.PermissionMode != "" && hasTools {
			opts = append(opts, runtime.WithPermissionModeHint(string(effectiveLevel)))
		}
	} else if delegateShellToAgsh && agExecRef != nil {
		opts = append(opts, runtime.WithPermissionPolicy(permission.NewAgshPolicy(agExecRef.Policy(), cwd)))
		opts = append(opts, runtime.WithPermissionModeHint(workspace.DescribeAgshMode(agExecRef.PolicyMode(), effectiveShellFC)))
	} else {
		opts = append(opts, runtime.WithPermissionPolicy(permission.NewModePolicy(effectiveLevel)))
		if hasTools {
			opts = append(opts, runtime.WithPermissionModeHint(string(effectiveLevel)))
		}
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

	var mcpMgr *mcpclient.Manager
	if len(cfg.MCPServers) > 0 {
		mcpOpts := cfg.MCPOptions
		if mcpOpts.OnProgress == nil && cfg.Sink != nil {
			sink := cfg.Sink
			mcpOpts.OnProgress = func(server string, progress, total float64, message string) {
				status := fmt.Sprintf("mcp:%s %.0f/%.0f", server, progress, total)
				if message != "" {
					status += " " + message
				}
				sink.Emit(runtime.Event{Type: runtime.EventStatus, Status: status})
			}
		}
		mgr, err := mcpclient.Connect(ctx, mcpOpts.ClientVersion, cfg.MCPServers, mcpOpts)
		if err != nil {
			cleanupOnErr(nil, closeShell)
			return nil, err
		}
		mcpMgr = mgr
		opts = append(opts, runtime.WithToolSources(mgr))
	}

	if len(cfg.AgentOptions) > 0 {
		opts = append(opts, cfg.AgentOptions...)
	}

	ag, err := runtime.New(opts...)
	if err != nil {
		cleanupOnErr(mcpMgr, closeShell)
		return nil, err
	}

	return &Harness{
		Agent:         ag,
		Router:        router,
		Store:         store,
		MCP:           mcpMgr,
		agsh:          agExecRef,
		cwd:           cwd,
		shellFC:       effectiveShellFC,
		delegateShell: delegateShellToAgsh,
		close: func() error {
			var errs []error
			if mcpMgr != nil {
				mcpMgr.Close()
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
