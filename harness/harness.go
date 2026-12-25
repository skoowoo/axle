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
	"github.com/skoowoo/axle/compact"
	"github.com/skoowoo/axle/env"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
)

// Config is the host-facing assembly input for one Agent.
type Config struct {
	Version      string
	Provider     runtime.Provider
	RouterConfig provider.RouterConfig
	Model        string
	Reasoning    runtime.ReasoningEffort

	Cwd              string
	ExtraAllowedDirs []string
	ReadOnlyDirs     []string
	FS               env.FS
	WrapFS           func(env.FS) env.FS
	// Exec optionally injects a custom env.Exec (for tests or bespoke hosts).
	// When nil, Open creates an agsh-backed env.AgshExec configured from Shell.
	Exec  env.Exec
	Shell *env.AgshConfig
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

	Permission       permission.Mode
	PermissionPolicy runtime.PermissionPolicy // if set, takes precedence over Permission mode
	Approver         runtime.Approver
	Prompter         tool.QuestionPrompter // if set, enables the built-in ask_user tool
	Instructions     string                // if non-empty, replaces DefaultBaseInstructions in StaticPrefix
	Sink             runtime.EventSink

	// AgentOptions are appended after Open's defaults, allowing callers to override or extend
	// any low-level runtime.Option (e.g. WithContextProvider, WithCompactor, WithStopCondition,
	// WithToolInterceptor) without abandoning harness.Open.
	AgentOptions []runtime.Option
}

// Harness is an assembled Agent plus the resources Open created.
type Harness struct {
	Agent  *runtime.Agent
	Router *provider.Router
	Store  runtime.SessionStore
	MCP    *mcpclient.Manager
	jsonl  *session.JSONLStore
	agsh   *env.AgshExec
	close  func()
}

// AgshEngine returns the live mutable *agsh.DefaultEngine backing this Harness (nil if bash is disabled or custom Exec is injected).
func (r *Harness) AgshEngine() *agsh.DefaultEngine {
	if r == nil || r.agsh == nil {
		return nil
	}
	return r.agsh.Engine()
}

// JSONLStore returns the on-disk session store when Open created one.
func (r *Harness) JSONLStore() *session.JSONLStore {
	if r == nil {
		return nil
	}
	return r.jsonl
}

// Close releases MCP connections and shell resources opened by Open.
func (r *Harness) Close() {
	if r != nil && r.close != nil {
		r.close()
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
		router = provider.BuildRouter(cfg.RouterConfig)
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

	// Delegate shell command policy and post-expansion approval directly to agsh
	// whenever we own the built-in agsh executor and are not running under
	// asynchronous SuspendApprover or a custom PermissionPolicy.
	delegateShellToAgsh := !cfg.DisableBuiltins && !cfg.DisableBash &&
		cfg.Exec == nil && cfg.PermissionPolicy == nil &&
		!runtime.IsSuspendApprover(cfg.Approver)

	rwDirs := append([]string(nil), cfg.ExtraAllowedDirs...)
	var tools []runtime.Tool
	var closeShell func() error
	var agExecRef *env.AgshExec
	if !cfg.DisableBuiltins {
		roDirs := append([]string(nil), cfg.ReadOnlyDirs...)
		if cfg.SkillSource != nil {
			roDirs = append(roDirs, skillDirsFromSource(ctx, cfg.SkillSource)...)
		}

		var bashExec env.Exec
		if !cfg.DisableBash {
			bashExec = cfg.Exec
			if bashExec == nil {
				agCfg := buildAgshConfig(cfg, cwd, rwDirs, delegateShellToAgsh)
				agExec, err := env.NewAgshExec(agCfg)
				if err != nil {
					return nil, fmt.Errorf("axle agsh: %w", err)
				}
				closeShell = agExec.Close
				agExecRef = agExec
				bashExec = agExec
			}
		}

		var fs env.FS = cfg.FS
		if fs == nil {
			localFS := env.NewLocalFS(cwd, rwDirs...)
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
	if cfg.Prompter != nil {
		tools = append(tools, tool.NewAskUserTool(cfg.Prompter))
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
		runtime.WithExtraAllowedDirs(rwDirs...),
		runtime.WithTools(tools...),
		runtime.WithCompactTrigger(compact.ThresholdTrigger(0.80)),
		runtime.WithCompactor(&compact.SummaryCompactor{Provider: prov}),
	}
	if strings.TrimSpace(cfg.Instructions) != "" {
		opts = append(opts, runtime.WithInstructions(cfg.Instructions))
	}
	if cfg.DisableProjectContext {
		opts = append(opts, runtime.WithProjectContext(nil))
	} else if cfg.ProjectContext != nil {
		opts = append(opts, runtime.WithProjectContext(cfg.ProjectContext))
	}
	if cfg.PermissionPolicy != nil {
		opts = append(opts, runtime.WithPermissionPolicy(cfg.PermissionPolicy))
		if cfg.Permission != "" {
			opts = append(opts, runtime.WithPermissionMode(string(cfg.Permission)))
		}
	} else if cfg.Shell != nil && cfg.Shell.FileConfig != nil && delegateShellToAgsh && agExecRef != nil {
		opts = append(opts, runtime.WithPermissionPolicy(permission.NewAgshPolicy(agExecRef.Policy(), cwd)))
		opts = append(opts, runtime.WithPermissionMode(describeAgshPromptMode(agExecRef.PolicyMode(), cfg.Shell.FileConfig)))
	} else {
		effectivePerm := cfg.Permission
		if effectivePerm == "" {
			effectivePerm = permission.ModeSafe
		}
		opts = append(opts, runtime.WithPermissionMode(string(effectivePerm)))
		if delegateShellToAgsh {
			opts = append(opts, runtime.WithPermissionPolicy(permission.NewWithDelegatedShell(effectivePerm)))
		} else {
			opts = append(opts, runtime.WithPermissionPolicy(permission.New(effectivePerm)))
		}
	}
	if cfg.SkillSource != nil {
		opts = append(opts, runtime.WithSkillSource(cfg.SkillSource))
	}
	if store != nil {
		opts = append(opts, runtime.WithSessionStore(store))
	}
	if cfg.Approver != nil {
		opts = append(opts, runtime.WithApprover(cfg.Approver))
	}
	if cfg.Sink != nil {
		opts = append(opts, runtime.WithEventSink(cfg.Sink))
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
		opts = append(opts, runtime.WithToolProvider(mgr))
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
	return &Harness{
		Agent:  ag,
		Router: router,
		Store:  store,
		MCP:    mcpMgr,
		jsonl:  jsonl,
		agsh:   agExecRef,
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
	if mode == agsh.ModeReadOnly {
		return "readonly"
	}
	if fc != nil && (len(fc.Command.AllowCategories) > 0 || len(fc.Path.AllowWrite) > 0 || mode == agsh.ModeAllowlist || mode == agsh.ModeBypass) {
		return "agsh"
	}
	return string(mode)
}

func buildAgshConfig(cfg Config, cwd string, rwDirs []string, delegateShellToAgsh bool) env.AgshConfig {
	var agCfg env.AgshConfig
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
			switch cfg.Permission {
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
			if cfg.Permission == permission.ModeReadOnly && cfg.PermissionPolicy == nil {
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
