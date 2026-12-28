package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/agsh"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

type Config = axlecfg.Config

func BuildRouter(cfg Config) *provider.Router {
	rc := cfg.RouterConfig(nil)
	rc.UserAgent = "axle/" + Version
	return provider.BuildRouter(rc)
}

// applyScopeToAgsh updates the live agsh.DefaultEngine for TUI session/always approvals.
func applyScopeToAgsh(eng *agsh.DefaultEngine, scopeKey string) {
	if eng == nil || scopeKey == "" {
		return
	}
	if prefix, ok := strings.CutPrefix(scopeKey, "bash:"); ok {
		if p := strings.TrimSpace(prefix); p != "" {
			eng.Allow(p)
		}
		return
	}
	if scopeKey == "edit" || scopeKey == "write" {
		eng.AllowWrite(".")
	}
}

type HarnessParams struct {
	Version           string
	Config            Config
	Cwd               string
	DisableWorkspace  bool
	DisableSession    bool
	ExtraDirs         []string
	SkillsDirs        []string
	Model             string
	Reasoning         runtime.ReasoningEffort
	PermissionMode    permission.Mode
	Shell             *workspace.AgshConfig
	Instructions      string
	MCPServers        []mcpclient.ServerConfig
	Approver          runtime.Approver
	QuestionPrompter  tool.QuestionPrompter
	Sink              runtime.EventSink
	ModelInterceptors []runtime.ModelInterceptor
	MaxSteps          int
	MaxTotalTokens    int
	Timeout           time.Duration
}

// resolveShellConfig loads axle's declarative agsh policy in precedence order:
//  1. Explicit --shell-config path (errors if unreadable/invalid)
//  2. Workspace-local <cwd>/.axle/agsh.json if present
//  3. User-level ~/.config/axle/agsh.json if present
//  4. Built-in unified 8/10 default (workspace.DefaultAgshFileConfig)
func resolveShellConfig(explicitPath, cwd string) (agsh.FileConfig, string, string, error) {
	homePath, _ := axlecfg.AgshConfigPath()
	return resolveShellConfigWithHome(explicitPath, cwd, homePath)
}

func resolveShellConfigWithHome(explicitPath, cwd, homePath string) (agsh.FileConfig, string, string, error) {
	labelFor := workspace.DescribeAgshFileConfig
	load := func(p string) (agsh.FileConfig, string, string, error) {
		fc, err := agsh.LoadConfigFile(p)
		if err != nil {
			return agsh.FileConfig{}, "", "", err
		}
		return fc, labelFor(fc), p, nil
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
	fc := workspace.DefaultAgshFileConfig()
	return fc, labelFor(fc), "", nil
}

// BuiltHarness wraps *axle.Harness with the CLI host's optional MCP manager.
type BuiltHarness struct {
	*axle.Harness
	MCP *mcpclient.Manager
}

func BuildHarness(ctx context.Context, p HarnessParams) (*BuiltHarness, error) {
	sessionDir := ""
	if !p.DisableSession && p.Config.DataDir != "" {
		sessionDir = filepath.Join(p.Config.DataDir, "sessions")
	}
	skillDirs := axlecfg.DefaultSkillDirs(p.Cwd, p.SkillsDirs...)
	routerCfg := p.Config.RouterConfig(nil)
	if strings.TrimSpace(routerCfg.UserAgent) == "" && strings.TrimSpace(p.Version) != "" {
		routerCfg.UserAgent = "axle/" + strings.TrimSpace(p.Version)
	}
	var agentOpts []runtime.Option
	if len(p.ModelInterceptors) > 0 {
		agentOpts = append(agentOpts, runtime.WithModelInterceptors(p.ModelInterceptors...))
	}
	if p.MaxSteps > 0 {
		agentOpts = append(agentOpts, runtime.WithMaxSteps(p.MaxSteps))
	}
	if p.MaxTotalTokens > 0 {
		agentOpts = append(agentOpts, runtime.WithMaxTotalTokens(p.MaxTotalTokens))
	}
	if p.Timeout > 0 {
		agentOpts = append(agentOpts, runtime.WithStopConditions(runtime.MaxDuration(p.Timeout)))
	}
	var wsCfg *axle.WorkspaceConfig
	if !p.DisableWorkspace {
		wsCfg = &axle.WorkspaceConfig{
			ExtraWritableDirs: p.ExtraDirs,
			ReadOnlyDirs:      skillDirs,
			Shell:             p.Shell,
		}
	}
	var mcpMgr *mcpclient.Manager
	var openOpts []axle.Option
	if mergedMCP := axlecfg.MergeMCPServers(p.Config.MCPServers, p.MCPServers); len(mergedMCP) > 0 {
		openOpts = append(openOpts, mcpclient.WithServers(
			mergedMCP,
			mcpclient.ConnectOptions{BestEffort: true, ClientVersion: p.Version},
			func(m *mcpclient.Manager) { mcpMgr = m },
		))
	}
	h, err := axle.Open(ctx, axle.Config{
		Router:           routerCfg,
		Model:            p.Model,
		Reasoning:        p.Reasoning,
		Cwd:              p.Cwd,
		DisableWorkspace: p.DisableWorkspace,
		Workspace:        wsCfg,
		Skills:           []runtime.SkillSource{skill.NewDirSource(skillDirs...)},
		PermissionMode:   p.PermissionMode,
		Instructions:     p.Instructions,
		Approver:         p.Approver,
		QuestionPrompter: p.QuestionPrompter,
		Sink:             p.Sink,
		SessionDir:       sessionDir,
		AgentOptions:     agentOpts,
	}, openOpts...)
	if err != nil {
		return nil, err
	}
	return &BuiltHarness{Harness: h, MCP: mcpMgr}, nil
}
