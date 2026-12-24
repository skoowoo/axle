package cli

import (
	"context"
	"path/filepath"

	"github.com/skoowoo/axle/agent"
	axlecfg "github.com/skoowoo/axle/config"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

type Config = axlecfg.Config

func ConfigPath() (string, error)                   { return axlecfg.ConfigPath() }
func SaveDefaultModel(model string) error           { return axlecfg.SaveDefaultModel(model) }
func saveDefaultModelAt(path, model string) error   { return axlecfg.SaveDefaultModelAt(path, model) }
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
func LoadConfig() Config                      { return axlecfg.Load() }
func BuildRouter(cfg Config) *provider.Router { return axlecfg.BuildRouter(cfg) }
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
	sessionDir := ""
	if p.Config.DataDir != "" {
		sessionDir = filepath.Join(p.Config.DataDir, "sessions")
	}
	rt, err := runtime.Open(ctx, runtime.Config{
		Version:              p.Version,
		ModelConfig:          p.Config,
		Cwd:                  p.Cwd,
		ExtraAllowedDirs:     p.ExtraDirs,
		ScanDefaultSkillDirs: true,
		SkillDirs:            p.SkillsDirs,
		Model:                p.Model,
		Reasoning:            p.Reasoning,
		Permission:           p.PermissionMode,
		HostInstructions:     p.HostInstructions,
		ReplaceBase:          p.ReplaceBase,
		MCPServers:           MergeMCPServers(p.Config.MCPServers, p.MCPServers),
		Approver:             p.Approver,
		Sink:                 p.Sink,
		SessionDir:           sessionDir,
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return rt.Agent, rt.Router, rt.JSONLStore(), rt.Close, nil
}
