// Package runtime assembles a ready-to-run Agent for host applications.
// Hosts supply provider, skills, tools, session storage, and instructions.
// Standalone CLI defaults such as ~/.config/axle and home skill directories
// stay in the CLI reference host.
package runtime

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/compact"
	"github.com/skoowoo/axle/config"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/sandbox"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skills"
	"github.com/skoowoo/axle/tool"
)

// Config is the host-facing assembly input for one Agent.
type Config struct {
	Version     string
	Provider    agent.Provider
	ModelConfig config.Config
	HTTPClient  *http.Client
	Model       string
	Reasoning   agent.ReasoningEffort

	Cwd              string
	ExtraAllowedDirs []string
	FS               sandbox.FS
	WrapFS           func(sandbox.FS) sandbox.FS
	Exec             sandbox.Exec
	Env              []string

	SkillSource          agent.SkillSource
	ScanDefaultSkillDirs bool
	SkillDirs            []string
	ExtraTools           []agent.Tool
	MCPServers           []mcpclient.ServerConfig

	SessionStore agent.SessionStore
	SessionDir   string

	Permission       permission.Mode
	Approver         agent.Approver
	HostInstructions string
	ReplaceBase      bool
	Sink             agent.EventSink
}

// Runtime is an assembled Agent plus the resources Open created.
type Runtime struct {
	Agent  *agent.Agent
	Router *provider.Router
	Store  agent.SessionStore
	jsonl  *session.JSONLStore
	close  func()
}

// JSONLStore returns the on-disk session store when Open created one.
func (r *Runtime) JSONLStore() *session.JSONLStore {
	if r == nil {
		return nil
	}
	return r.jsonl
}

// Close releases MCP connections opened by Open.
func (r *Runtime) Close() {
	if r != nil && r.close != nil {
		r.close()
	}
}

// Open builds an Agent from host-supplied config. It does not read
// ~/.config/axle or scan home skill directories unless asked.
func Open(ctx context.Context, cfg Config) (*Runtime, error) {
	cwd := strings.TrimSpace(cfg.Cwd)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	prov := cfg.Provider
	var router *provider.Router
	if prov == nil {
		router = config.BuildRouterWithClient(cfg.ModelConfig, cfg.HTTPClient)
		prov = router
	} else if r, ok := cfg.Provider.(*provider.Router); ok {
		router = r
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" || model == "default" {
		model = cfg.ModelConfig.DefaultModel
	}
	contextWindow := 200_000
	if router != nil {
		if info, ok := router.LookupModel(ctx, model); ok && info.ContextWindow > 0 {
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

	allowDirs := append([]string(nil), cfg.ExtraAllowedDirs...)
	skillSrc := cfg.SkillSource
	if cfg.ScanDefaultSkillDirs {
		skillDirs := config.DefaultSkillDirs(cwd, cfg.SkillDirs...)
		allowDirs = append(allowDirs, skillDirs...)
		if skillSrc == nil {
			skillSrc = skills.NewDirSource(skillDirs...)
		}
	}
	if skillSrc != nil {
		allowDirs = append(allowDirs, skillDirsFromSource(ctx, skillSrc)...)
	}

	var fs sandbox.FS = cfg.FS
	if fs == nil {
		fs = sandbox.NewLocalFS(cwd, allowDirs...)
	}
	if cfg.WrapFS != nil {
		fs = cfg.WrapFS(fs)
	}

	execRunner := cfg.Exec
	if execRunner == nil {
		execRunner = &sandbox.LocalExec{DefaultCwd: cwd, BaseEnv: cfg.Env}
	}

	tools := tool.DefaultBuiltins(fs, execRunner)
	if len(cfg.ExtraTools) > 0 {
		tools = append(tools, cfg.ExtraTools...)
	}

	opts := []agent.Option{
		agent.WithProvider(prov),
		agent.WithModel(model),
		agent.WithContextWindow(contextWindow),
		agent.WithReasoning(cfg.Reasoning),
		agent.WithCwd(cwd),
		agent.WithExtraAllowedDirs(allowDirs...),
		agent.WithHostInstructions(cfg.HostInstructions, cfg.ReplaceBase),
		agent.WithTools(tools...),
		agent.WithCompactTrigger(compact.ThresholdTrigger(0.80)),
		agent.WithCompactor(&compact.SummaryCompactor{Provider: prov}),
	}
	if cfg.Permission != "" {
		opts = append(opts, agent.WithPermissionPolicy(permission.New(cfg.Permission)))
	}
	if skillSrc != nil {
		opts = append(opts, agent.WithSkillSource(skillSrc))
	}
	if store != nil {
		opts = append(opts, agent.WithSessionStore(store))
	}
	if cfg.Approver != nil {
		opts = append(opts, agent.WithApprover(cfg.Approver))
	}
	if cfg.Sink != nil {
		opts = append(opts, agent.WithEventSink(cfg.Sink))
	}

	var mcpMgr *mcpclient.Manager
	if len(cfg.MCPServers) > 0 {
		mgr, err := mcpclient.Connect(ctx, cfg.Version, cfg.MCPServers)
		if err != nil {
			return nil, err
		}
		mcpMgr = mgr
		opts = append(opts, agent.WithToolProvider(mgr))
	}

	ag, err := agent.New(opts...)
	if err != nil {
		if mcpMgr != nil {
			mcpMgr.Close()
		}
		return nil, err
	}
	return &Runtime{
		Agent:  ag,
		Router: router,
		Store:  store,
		jsonl:  jsonl,
		close: func() {
			if mcpMgr != nil {
				mcpMgr.Close()
			}
		},
	}, nil
}

func skillDirsFromSource(ctx context.Context, src agent.SkillSource) []string {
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
