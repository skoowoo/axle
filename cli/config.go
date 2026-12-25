package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	axlecfg "github.com/skoowoo/axle/config"
	"github.com/skoowoo/axle/env"
	"github.com/skoowoo/axle/harness"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skills"
	"github.com/skoowoo/axle/tool"
)

type Config = axlecfg.Config

func ConfigPath() (string, error)                   { return axlecfg.ConfigPath() }
func AgshConfigPath() (string, error)               { return axlecfg.AgshConfigPath() }
func SaveDefaultModel(model string) error           { return axlecfg.SaveDefaultModel(model) }
func saveDefaultModelAt(path, model string) error   { return axlecfg.SaveDefaultModelAt(path, model) }
func SaveAgshAllow(path, scopeKey string) error     { return axlecfg.SaveAgshAllow(path, scopeKey) }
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
	Version        string
	Config         Config
	Cwd            string
	ExtraDirs      []string
	SkillsDirs     []string
	Model          string
	Reasoning      runtime.ReasoningEffort
	PermissionMode permission.Mode
	Shell          *env.AgshConfig
	Instructions   string
	MCPServers     []mcpclient.ServerConfig
	Approver       runtime.Approver
	Prompter       tool.QuestionPrompter
	Sink           runtime.EventSink
}

// resolveShellConfig loads axle's declarative agsh policy in precedence order:
//  1. Explicit --shell-config path (errors if unreadable/invalid)
//  2. Workspace-local <cwd>/.axle/agsh.json if present
//  3. User-level ~/.config/axle/agsh.json if present
//  4. Built-in defaults: autonomous workspace boundary for headless, safe mode for TUI
func resolveShellConfig(explicitPath, cwd string, isOneShot bool) (agsh.FileConfig, string, string, error) {
	homePath, _ := axlecfg.AgshConfigPath()
	return resolveShellConfigWithHome(explicitPath, cwd, homePath, isOneShot)
}

func resolveShellConfigWithHome(explicitPath, cwd, homePath string, isOneShot bool) (agsh.FileConfig, string, string, error) {
	load := func(p string) (agsh.FileConfig, string, string, error) {
		fc, err := agsh.LoadConfigFile(p)
		if err != nil {
			return agsh.FileConfig{}, "", "", err
		}
		label := strings.TrimSpace(fc.Mode)
		if label == "" {
			label = "safe"
		}
		return fc, label, p, nil
	}
	if p := strings.TrimSpace(explicitPath); p != "" {
		return load(p)
	}
	if projPath := axlecfg.ProjectAgshConfigPath(cwd); projPath != "" {
		if _, err := os.Stat(projPath); err == nil {
			return load(projPath)
		}
	}
	if hp := strings.TrimSpace(homePath); hp != "" {
		if _, err := os.Stat(hp); err == nil {
			return load(hp)
		}
	}
	if isOneShot {
		return env.DefaultHeadlessAgshConfig(), "agsh", "", nil
	}
	return env.DefaultInteractiveAgshConfig(), "safe", "", nil
}

func BuildHarness(ctx context.Context, p BuildAgentParams) (*harness.Harness, error) {
	sessionDir := ""
	if p.Config.DataDir != "" {
		sessionDir = filepath.Join(p.Config.DataDir, "sessions")
	}
	skillDirs := DefaultSkillDirs(p.Cwd, p.SkillsDirs...)
	return harness.Open(ctx, harness.Config{
		Version:          p.Version,
		RouterConfig:     p.Config.RouterConfig(nil),
		Cwd:              p.Cwd,
		ExtraAllowedDirs: p.ExtraDirs,
		ReadOnlyDirs:     skillDirs,
		SkillSource:      skills.NewDirSource(skillDirs...),
		Model:            p.Model,
		Reasoning:        p.Reasoning,
		Permission:       p.PermissionMode,
		Shell:            p.Shell,
		Instructions:     p.Instructions,
		MCPServers:       MergeMCPServers(p.Config.MCPServers, p.MCPServers),
		Approver:         p.Approver,
		Prompter:         p.Prompter,
		Sink:             p.Sink,
		SessionDir:       sessionDir,
	})
}

func BuildAgent(ctx context.Context, p BuildAgentParams) (*runtime.Agent, *provider.Router, *session.JSONLStore, func(), error) {
	rt, err := BuildHarness(ctx, p)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return rt.Agent, rt.Router, rt.JSONLStore(), rt.Close, nil
}
