// Package harness assembles a ready-to-run Agent for host applications.
// Hosts supply provider, skills, tools, session storage, and instructions.
// Standalone CLI defaults such as ~/.config/axle and home skill directories
// stay in the CLI reference host.
package harness

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/compact"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/sandbox"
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
	FS               sandbox.FS
	WrapFS           func(sandbox.FS) sandbox.FS
	Exec             sandbox.Exec
	Env              []string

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
	Instructions     string // if non-empty, replaces DefaultBaseInstructions in StaticPrefix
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
	close  func()
}

// JSONLStore returns the on-disk session store when Open created one.
func (r *Harness) JSONLStore() *session.JSONLStore {
	if r == nil {
		return nil
	}
	return r.jsonl
}

// Close releases MCP connections opened by Open.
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

	rwDirs := append([]string(nil), cfg.ExtraAllowedDirs...)
	var tools []runtime.Tool
	if !cfg.DisableBuiltins {
		roDirs := append([]string(nil), cfg.ReadOnlyDirs...)
		if cfg.SkillSource != nil {
			roDirs = append(roDirs, skillDirsFromSource(ctx, cfg.SkillSource)...)
		}

		var fs sandbox.FS = cfg.FS
		if fs == nil {
			localFS := sandbox.NewLocalFS(cwd, rwDirs...)
			if len(roDirs) > 0 {
				localFS.WithReadOnlyDirs(roDirs...)
			}
			fs = localFS
		}
		if cfg.WrapFS != nil {
			fs = cfg.WrapFS(fs)
		}

		var bashExec sandbox.Exec
		if !cfg.DisableBash {
			bashExec = cfg.Exec
			if bashExec == nil {
				bashExec = &sandbox.LocalExec{DefaultCwd: cwd, BaseEnv: cfg.Env}
			}
		}
		tools = tool.DefaultBuiltins(fs, bashExec)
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
	} else if cfg.Permission != "" {
		opts = append(opts, runtime.WithPermissionPolicy(permission.New(cfg.Permission)))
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
		return nil, err
	}
	return &Harness{
		Agent:  ag,
		Router: router,
		Store:  store,
		MCP:    mcpMgr,
		jsonl:  jsonl,
		close: func() {
			if mcpMgr != nil {
				mcpMgr.Close()
			}
		},
	}, nil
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
