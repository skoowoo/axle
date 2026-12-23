package cli

import (
	"context"
	"os"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/compact"
	axlecfg "github.com/skoowoo/axle/config"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/sandbox"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skills"
	"github.com/skoowoo/axle/tool"
)

type Config = axlecfg.Config

func ConfigPath() (string, error)               { return axlecfg.ConfigPath() }
func SaveDefaultModel(model string) error       { return axlecfg.SaveDefaultModel(model) }
func saveDefaultModelAt(path, model string) error { return axlecfg.SaveDefaultModelAt(path, model) }
func SaveMCPServer(sc mcpclient.ServerConfig) error { return axlecfg.SaveMCPServer(sc) }
func saveMCPServerAt(path string, sc mcpclient.ServerConfig) error {
	return axlecfg.SaveMCPServerAt(path, sc)
}
func RemoveMCPServer(name string) (bool, error) { return axlecfg.RemoveMCPServer(name) }
func removeMCPServerAt(path, name string) (bool, error) {
	return axlecfg.RemoveMCPServerAt(path, name)
}
func DefaultSkillDirs(cwd string, extra ...string) []string {
	return axlecfg.DefaultSkillDirs(cwd, extra...)
}
func MergeMCPServers(base map[string]mcpclient.ServerConfig, overrides []mcpclient.ServerConfig) []mcpclient.ServerConfig {
	return axlecfg.MergeMCPServers(base, overrides)
}
func OpenSessionStore(cfg Config) (*session.JSONLStore, error) {
	return axlecfg.OpenSessionStore(cfg)
}
func LoadConfig() Config                        { return axlecfg.Load() }
func BuildRouter(cfg Config) *provider.Router   { return axlecfg.BuildRouter(cfg) }
func ParseMCPConfigJSON(raw string) ([]mcpclient.ServerConfig, error) {
	return axlecfg.ParseMCPConfigJSON(raw)
}

type BuildAgentParams struct {
	Version          string
	Config           Config
	Cwd              string
	ExtraDirs        []string
	SkillsDirs       []string
	Model            string
	Reasoning        agent.ReasoningEffort
	PermissionMode   permission.Mode
	HostInstructions string
	ReplaceBase      bool
	MCPServers       []mcpclient.ServerConfig
	Approver         agent.Approver
	Sink             agent.EventSink
}

func BuildAgent(ctx context.Context, p BuildAgentParams) (*agent.Agent, *provider.Router, *session.JSONLStore, func(), error) {
	router := BuildRouter(p.Config)
	cwd := p.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	model := p.Model
	if model == "" || model == "default" {
		model = p.Config.DefaultModel
	}

	contextWindow := 200_000
	if info, ok := router.LookupModel(ctx, model); ok && info.ContextWindow > 0 {
		contextWindow = info.ContextWindow
	}

	store, err := OpenSessionStore(p.Config)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	skillDirs := DefaultSkillDirs(cwd, p.SkillsDirs...)

	allowDirs := append([]string(nil), p.ExtraDirs...)
	allowDirs = append(allowDirs, skillDirs...)
	fs := sandbox.NewLocalFS(cwd, allowDirs...)
	execRunner := &sandbox.LocalExec{DefaultCwd: cwd}

	opts := []agent.Option{
		agent.WithProvider(router),
		agent.WithModel(model),
		agent.WithContextWindow(contextWindow),
		agent.WithReasoning(p.Reasoning),
		agent.WithCwd(cwd),
		agent.WithExtraAllowedDirs(allowDirs...),
		agent.WithHostInstructions(p.HostInstructions, p.ReplaceBase),
		agent.WithTools(tool.DefaultBuiltins(fs, execRunner)...),
		agent.WithPermissionPolicy(permission.New(p.PermissionMode)),
		agent.WithSkillSource(skills.NewDirSource(skillDirs...)),
		agent.WithCompactTrigger(compact.ThresholdTrigger(0.80)),
		agent.WithCompactor(&compact.SummaryCompactor{Provider: router}),
	}
	if store != nil {
		opts = append(opts, agent.WithSessionStore(store))
	}
	if p.Approver != nil {
		opts = append(opts, agent.WithApprover(p.Approver))
	}
	if p.Sink != nil {
		opts = append(opts, agent.WithEventSink(p.Sink))
	}

	mcpServers := MergeMCPServers(p.Config.MCPServers, p.MCPServers)
	var mcpMgr *mcpclient.Manager
	if len(mcpServers) > 0 {
		mgr, err := mcpclient.Connect(ctx, p.Version, mcpServers)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		mcpMgr = mgr
		opts = append(opts, agent.WithToolProvider(mgr))
	}

	ag, err := agent.New(opts...)
	if err != nil {
		if mcpMgr != nil {
			mcpMgr.Close()
		}
		return nil, nil, nil, nil, err
	}
	cleanup := func() {
		if mcpMgr != nil {
			mcpMgr.Close()
		}
	}
	return ag, router, store, cleanup, nil
}
