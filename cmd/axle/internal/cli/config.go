package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle"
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

// applyScopeToPolicy updates the live permission.Engine for TUI session/always approvals.
func applyScopeToPolicy(eng *permission.Engine, scopeKey string) {
	if eng == nil || scopeKey == "" {
		return
	}
	if prefix, ok := strings.CutPrefix(scopeKey, "bash:"); ok {
		if p := strings.TrimSpace(prefix); p != "" {
			eng.AllowCommand(p)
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

// resolveShellConfig loads axle's declarative policy in precedence order:
//  1. Explicit --shell-config path (errors if unreadable/invalid)
//  2. Workspace-local <cwd>/.axle/agsh.json if present
//  3. User-level ~/.config/axle/agsh.json if present
//  4. Built-in standard preset (permission.Preset(permission.ModeStandard))
func resolveShellConfig(explicitPath, cwd string) (permission.FileConfig, string, string, error) {
	homePath, _ := axlecfg.AgshConfigPath()
	return resolveShellConfigWithHome(explicitPath, cwd, homePath)
}

func resolveShellConfigWithHome(explicitPath, cwd, homePath string) (permission.FileConfig, string, string, error) {
	load := func(p string) (permission.FileConfig, string, string, error) {
		fc, err := permission.LoadConfigFile(p)
		if err != nil {
			return permission.FileConfig{}, "", "", err
		}
		return fc, permission.LabelForConfig(fc), p, nil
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
	fc, _ := permission.Preset(permission.ModeStandard)
	return fc, string(permission.ModeStandard), "", nil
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
	var stopConds []runtime.StopCondition
	if p.Timeout > 0 {
		stopConds = append(stopConds, runtime.MaxDuration(p.Timeout))
	}
	wsCfg := axle.WorkspaceConfig{
		Cwd:     p.Cwd,
		Disable: p.DisableWorkspace,
	}
	if !p.DisableWorkspace {
		wsCfg.ExtraWritableDirs = p.ExtraDirs
		wsCfg.Shell = p.Shell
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
	var sinks []axle.EventSink
	if p.Sink != nil {
		sinks = []axle.EventSink{p.Sink}
	}
	h, err := axle.Open(ctx, axle.Config{
		Model: axle.ModelConfig{
			Name:         p.Model,
			Router:       routerCfg,
			Reasoning:    p.Reasoning,
			Interceptors: p.ModelInterceptors,
		},
		Prompt: axle.PromptConfig{
			Instructions: p.Instructions,
		},
		Tools: axle.ToolsConfig{
			Skills:           []runtime.SkillSource{skill.NewDirSource(skillDirs...)},
			QuestionPrompter: p.QuestionPrompter,
		},
		Workspace: wsCfg,
		Safety: axle.SafetyConfig{
			Mode:           p.PermissionMode,
			Approver:       p.Approver,
			StopConditions: stopConds,
			MaxSteps:       p.MaxSteps,
			MaxTotalTokens: p.MaxTotalTokens,
		},
		Session: axle.SessionConfig{
			Dir: sessionDir,
		},
		Sinks: sinks,
	}, openOpts...)
	if err != nil {
		return nil, err
	}
	return &BuiltHarness{Harness: h, MCP: mcpMgr}, nil
}
