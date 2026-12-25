// Package harness assembles a ready-to-run Agent for host applications.
// Hosts supply provider, skills, tools, session storage, and instructions.
// Standalone CLI defaults such as ~/.config/axle and home skill directories
// stay in the CLI reference host.
package harness

import (
	"context"
	"encoding/json"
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

// Config is the host-facing assembly input for one Agent.
type Config struct {
	Version      string
	Provider     runtime.Provider
	RouterConfig provider.RouterConfig
	Model        string
	Reasoning    runtime.ReasoningEffort

	Cwd               string
	ExtraWritableDirs []string
	ReadOnlyDirs      []string
	FS                workspace.FS
	WrapFS            func(workspace.FS) workspace.FS
	// Exec optionally injects a custom workspace.Exec (for tests or bespoke hosts).
	// When nil, Open creates an agsh-backed workspace.AgshExec configured from Shell.
	Exec  workspace.Exec
	Shell *workspace.AgshConfig
	Env   []string

	// Built-in workspace tools (read, glob, grep, edit, write, bash) are enabled by default.
	DisableBuiltins bool
	DisableBash     bool

	// ProjectContext controls AGENTS.md / CLAUDE.md loading from Cwd (enabled by default).
	// Set DisableProjectContext to true to skip automatic disk reads, or supply ProjectContext
	// to load instructions from a custom source (e.g. DB or memory).
	ProjectContext        runtime.ProjectContextSource
	DisableProjectContext bool

	SkillSource runtime.SkillSource
	ExtraTools  []runtime.Tool
	MCPServers  []mcpclient.ServerConfig
	MCPOptions  mcpclient.ConnectOptions

	SessionStore runtime.SessionStore
	SessionDir   string

	PermissionMode   permission.Mode
	PermissionPolicy runtime.PermissionPolicy // if set, takes precedence over PermissionMode
	Approver         runtime.Approver
	QuestionPrompter tool.QuestionPrompter // if set, enables the built-in ask_user tool
	Instructions     string                // if non-empty, replaces DefaultBaseInstructions in StaticPrefix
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
	jsonl         *session.JSONLStore
	agsh          *workspace.AgshExec
	cwd           string
	shellFC       *agsh.FileConfig
	delegateShell bool
	close         func()
}

// SetPermissionMode updates the active permission mode across both the Agent's
// PermissionPolicy/prompt hint and the backing agsh PolicyEngine (preserving all
// PathGuard, deny, and ask guardrails).
func (h *Harness) SetPermissionMode(mode permission.Mode) error {
	if h == nil || h.Agent == nil {
		return nil
	}
	var agMode agsh.Mode
	switch mode {
	case permission.ModeReadOnly:
		agMode = agsh.ModeReadOnly
	case permission.ModeBypass:
		agMode = agsh.ModeBypass
	case permission.ModeSafe:
		agMode = agsh.ModeSafe
	default:
		return fmt.Errorf("unknown permission mode: %q", mode)
	}
	if eng := h.AgshEngine(); eng != nil {
		if h.delegateShell {
			eng.SetMode(agMode)
		} else if mode == permission.ModeReadOnly {
			eng.SetMode(agsh.ModeReadOnly)
		} else {
			eng.SetMode(agsh.ModeBypass)
		}
		if h.shellFC != nil && h.delegateShell {
			h.Agent.SetPermissionPolicy(permission.NewAgshPolicy(eng, h.cwd))
			h.Agent.SetPermissionModeHint(describeAgshPromptMode(agMode, h.shellFC))
			return nil
		}
	}
	h.Agent.SetPermissionModeHint(string(mode))
	if h.delegateShell {
		h.Agent.SetPermissionPolicy(permission.NewModePolicyWithAgshShell(mode))
	} else {
		h.Agent.SetPermissionPolicy(permission.NewModePolicy(mode))
	}
	return nil
}

// AgshEngine returns the live mutable *agsh.DefaultEngine backing this Harness (nil if bash is disabled or custom Exec is injected).
func (h *Harness) AgshEngine() *agsh.DefaultEngine {
	if h == nil || h.agsh == nil {
		return nil
	}
	return h.agsh.Engine()
}

// JSONLStore returns the on-disk session store when Open created one.
func (h *Harness) JSONLStore() *session.JSONLStore {
	if h == nil {
		return nil
	}
	return h.jsonl
}

// Close releases MCP connections and shell resources opened by Open.
func (h *Harness) Close() {
	if h != nil && h.close != nil {
		h.close()
	}
}

// Open builds an Agent from host-supplied config. It does not read
// ~/.config/axle or scan home skill directories, and performs no network
// model-list requests during startup.
func Open(ctx context.Context, cfg Config) (*Harness, error) {
	cwd := strings.TrimSpace(cfg.Cwd)
	if cwd == "" && !cfg.DisableBuiltins {
		cwd, _ = os.Getwd()
	}

	prov := cfg.Provider
	var router *provider.Router
	if prov == nil {
		routerCfg := cfg.RouterConfig
		if strings.TrimSpace(routerCfg.UserAgent) == "" && strings.TrimSpace(cfg.Version) != "" {
			routerCfg.UserAgent = "axle/" + strings.TrimSpace(cfg.Version)
		}
		router = provider.BuildRouter(routerCfg)
		prov = router
	} else if r, ok := cfg.Provider.(*provider.Router); ok {
		router = r
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" || model == "default" {
		model = cfg.RouterConfig.DefaultModel
	}
	contextWindow := 200_000
	if router != nil {
		// Use static preset lookup (zero network latency on startup).
		if info, ok := router.LookupPresetModel(model); ok && info.ContextWindow > 0 {
			contextWindow = info.ContextWindow
		}
	}

	store := cfg.SessionStore
	var jsonl *session.JSONLStore
	if store == nil && strings.TrimSpace(cfg.SessionDir) != "" {
		var err error
		jsonl, err = session.NewJSONLStore(cfg.SessionDir)
		if err != nil {
			return nil, fmt.Errorf("axle session store: %w", err)
		}
		store = jsonl
	}
	if store == nil {
		store = session.NewMemoryStore()
	}

	// Delegate shell command policy and post-expansion approval directly to agsh
	// whenever we own the built-in agsh executor and are not running under
	// asynchronous SuspendApprover or a custom PermissionPolicy.
	delegateShellToAgsh := !cfg.DisableBuiltins && !cfg.DisableBash &&
		cfg.Exec == nil && cfg.PermissionPolicy == nil &&
		!runtime.IsSuspendApprover(cfg.Approver)

	rwDirs := append([]string(nil), cfg.ExtraWritableDirs...)
	var tools []runtime.Tool
	var closeShell func() error
	var agExecRef *workspace.AgshExec
	if !cfg.DisableBuiltins {
		roDirs := append([]string(nil), cfg.ReadOnlyDirs...)
		if cfg.SkillSource != nil {
			roDirs = append(roDirs, skillDirsFromSource(ctx, cfg.SkillSource)...)
		}

		var bashExec workspace.Exec
		if !cfg.DisableBash {
			bashExec = cfg.Exec
			if bashExec == nil {
				agCfg := buildAgshConfig(cfg, cwd, rwDirs, delegateShellToAgsh)
				agExec, err := workspace.NewAgshExec(agCfg)
				if err != nil {
					return nil, fmt.Errorf("axle agsh: %w", err)
				}
				closeShell = agExec.Close
				agExecRef = agExec
				bashExec = agExec
			}
		}

		var fs workspace.FS = cfg.FS
		if fs == nil {
			localFS := workspace.NewLocalFS(cwd, rwDirs...)
			if len(roDirs) > 0 {
				localFS.WithReadOnlyDirs(roDirs...)
			}
			// Bind LocalFS to the same agsh.PathGuard so allow_read/allow_write/
			// deny_read/deny_write/sensitive-path rules apply identically to file tools and bash.
			if agExecRef != nil && agExecRef.PathGuard() != nil {
				localFS.WithPathGuard(agExecRef.PathGuard())
			}
			fs = localFS
		}
		if cfg.WrapFS != nil {
			fs = cfg.WrapFS(fs)
		}

		tools = tool.DefaultBuiltins(fs, bashExec)
	}
	if cfg.QuestionPrompter != nil {
		tools = append(tools, tool.NewAskUserTool(cfg.QuestionPrompter))
	}
	if len(cfg.ExtraTools) > 0 {
		tools = append(tools, cfg.ExtraTools...)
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
	}
	if strings.TrimSpace(cfg.Instructions) != "" {
		opts = append(opts, runtime.WithInstructions(cfg.Instructions))
	} else {
		opts = append(opts, runtime.WithInstructions(prompt.DefaultBaseInstructions))
	}
	if cfg.DisableProjectContext {
		opts = append(opts, runtime.WithProjectContext(nil))
	} else if cfg.ProjectContext != nil {
		opts = append(opts, runtime.WithProjectContext(cfg.ProjectContext))
	} else if cwd != "" {
		opts = append(opts, runtime.WithProjectContext(workspace.ProjectContextSource()))
	}
	if cfg.PermissionPolicy != nil {
		opts = append(opts, runtime.WithPermissionPolicy(cfg.PermissionPolicy))
		if cfg.PermissionMode != "" {
			opts = append(opts, runtime.WithPermissionModeHint(string(cfg.PermissionMode)))
		}
	} else if cfg.Shell != nil && cfg.Shell.FileConfig != nil && delegateShellToAgsh && agExecRef != nil {
		opts = append(opts, runtime.WithPermissionPolicy(permission.NewAgshPolicy(agExecRef.Policy(), cwd)))
		opts = append(opts, runtime.WithPermissionModeHint(describeAgshPromptMode(agExecRef.PolicyMode(), cfg.Shell.FileConfig)))
	} else {
		effectivePerm := cfg.PermissionMode
		if effectivePerm == "" {
			effectivePerm = permission.ModeSafe
		}
		opts = append(opts, runtime.WithPermissionModeHint(string(effectivePerm)))
		if delegateShellToAgsh {
			opts = append(opts, runtime.WithPermissionPolicy(permission.NewModePolicyWithAgshShell(effectivePerm)))
		} else {
			opts = append(opts, runtime.WithPermissionPolicy(permission.NewModePolicy(effectivePerm)))
		}
	}
	if cfg.SkillSource != nil {
		opts = append(opts,
			runtime.WithSkillSources(cfg.SkillSource),
			runtime.WithToolSources(skill.NewToolSource(cfg.SkillSource)),
		)
	}
	if store != nil {
		opts = append(opts,
			runtime.WithSessionStore(store),
			runtime.WithToolSources(session.NewRecallToolSource(store)),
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
		mgr, err := mcpclient.Connect(ctx, cfg.Version, cfg.MCPServers, mcpOpts)
		if err != nil {
			if closeShell != nil {
				_ = closeShell()
			}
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
		if mcpMgr != nil {
			mcpMgr.Close()
		}
		if closeShell != nil {
			_ = closeShell()
		}
		return nil, err
	}
	var shellFC *agsh.FileConfig
	if cfg.Shell != nil {
		shellFC = cfg.Shell.FileConfig
	}
	return &Harness{
		Agent:         ag,
		Router:        router,
		Store:         store,
		MCP:           mcpMgr,
		jsonl:         jsonl,
		agsh:          agExecRef,
		cwd:           cwd,
		shellFC:       shellFC,
		delegateShell: delegateShellToAgsh,
		close: func() {
			if mcpMgr != nil {
				mcpMgr.Close()
			}
			if closeShell != nil {
				_ = closeShell()
			}
		},
	}, nil
}

func describeAgshPromptMode(mode agsh.Mode, fc *agsh.FileConfig) string {
	return workspace.DescribeAgshMode(mode, fc)
}

func buildAgshConfig(cfg Config, cwd string, rwDirs []string, delegateShellToAgsh bool) workspace.AgshConfig {
	var agCfg workspace.AgshConfig
	if cfg.Shell != nil {
		agCfg = *cfg.Shell
	}
	if strings.TrimSpace(agCfg.DefaultCwd) == "" {
		agCfg.DefaultCwd = cwd
	}
	if len(agCfg.ExtraWritableDirs) == 0 && len(rwDirs) > 0 {
		agCfg.ExtraWritableDirs = rwDirs
	}
	if len(agCfg.BaseEnv) == 0 && len(cfg.Env) > 0 {
		agCfg.BaseEnv = cfg.Env
	}

	if agCfg.FileConfig == nil && !agCfg.ModeSet && !agCfg.ReadOnly {
		agCfg.ModeSet = true
		if delegateShellToAgsh {
			switch cfg.PermissionMode {
			case permission.ModeReadOnly:
				agCfg.Mode = agsh.ModeReadOnly
			case permission.ModeBypass:
				agCfg.Mode = agsh.ModeBypass
			default:
				agCfg.Mode = agsh.ModeSafe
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

	if delegateShellToAgsh && agCfg.Approver == nil && cfg.Approver != nil {
		agCfg.Approver = bridgeAgshApprover(cfg.Approver)
	}
	return agCfg
}

// bridgeAgshApprover forwards agsh post-expansion and batch pre-flight approval
// requests directly to axle's runtime.Approver (such as the TUI approval bar or CLI prompt),
// attaching structured policy metadata in ToolCall.Meta so downstream UIs never have to
// re-parse the formatted display string.
func bridgeAgshApprover(app runtime.Approver) agsh.Approver {
	return agsh.ApproverFunc(func(ctx context.Context, req agsh.ApprovalRequest) (bool, error) {
		dangerous := req.Decision.Category == agsh.CategoryDestructive
		meta := map[string]any{
			"agsh_structured": true,
			"dangerous":       dangerous,
		}
		var display string
		switch req.Kind {
		case "batch":
			display = req.Script
			if len(req.SubItems) > 0 {
				meta["batch_items"] = req.SubItems
			}
			if !dangerous && len(req.Scopes) > 0 {
				keys := make([]string, len(req.Scopes))
				for i, s := range req.Scopes {
					keys[i] = "bash:" + s
				}
				meta["scope_keys"] = keys
				if len(req.Scopes) == 1 {
					meta["scope_key"] = keys[0]
					meta["scope_label"] = req.Scopes[0]
				}
			}
		case "file":
			display = fmt.Sprintf("> %s", req.Path)
		default:
			display = formatArgvForDisplay(req.Argv)
			if !dangerous && req.Decision.Scope != "" {
				key := "bash:" + req.Decision.Scope
				meta["scope_key"] = key
				meta["scope_label"] = req.Decision.Scope
				meta["scope_keys"] = []string{key}
			}
		}
		payload, _ := json.Marshal(struct {
			Command string `json:"command"`
		}{Command: display})
		reason := req.Decision.Reason
		if reason == "" {
			reason = "shell operation requires approval"
		}
		ok, err := app.Approve(ctx, runtime.ToolCall{
			Name:  "bash",
			Input: payload,
			Meta:  meta,
		}, reason)
		if err != nil {
			if rej, isRej := runtime.AsUserRejectionError(err); isRej {
				return false, &agsh.RejectionError{Reason: rej.Reason}
			}
			return false, err
		}
		return ok, nil
	})
}

func formatArgvForDisplay(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	parts := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n\"'$`|&;<>()\\") {
			parts[i] = fmt.Sprintf("%q", a)
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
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
