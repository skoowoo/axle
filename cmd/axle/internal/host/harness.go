package host

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
)

// BuildRouter builds a configured provider.Router with the host User-Agent.
func BuildRouter(cfg axlecfg.Config, version string) *provider.Router {
	rc := cfg.RouterConfig(nil)
	if strings.TrimSpace(version) != "" {
		rc.UserAgent = "axle/" + strings.TrimSpace(version)
	}
	return provider.BuildRouter(rc)
}

// Config describes how a host surface (CLI, TUI, ACP) opens an axle.Harness.
type Config struct {
	Version           string
	Config            axlecfg.Config
	Cwd               string
	DisableWorkspace  bool
	DisableSession    bool
	ExtraDirs         []string
	SkillsDirs        []string
	Model             string
	Reasoning         runtime.ReasoningEffort
	PermissionMode    permission.Mode
	Policy            Policy
	Instructions      string
	MCPServers        []mcpclient.ServerConfig
	Approver          runtime.Approver
	QuestionPrompter  tool.QuestionPrompter
	Sink              runtime.EventSink
	ModelInterceptors []runtime.ModelInterceptor
	MaxSteps          int
	MaxTotalTokens    int
	Timeout           time.Duration
	AsyncCompaction   bool
}

// Harness bundles *axle.Harness with the host's MCP manager and SessionService.
type Harness struct {
	*axle.Harness
	MCP      *mcpclient.Manager
	Sessions *SessionService
}

// ModelCatalog returns the harness's ModelCatalog port, or a true nil interface when unset.
func (b *Harness) ModelCatalog() ModelCatalog {
	if b == nil || b.Harness == nil || b.Router == nil {
		return nil
	}
	return b.Router
}

// SessionCatalog returns the harness's SessionCatalog port, or a true nil interface when unset.
func (b *Harness) SessionCatalog() SessionCatalog {
	if b == nil || b.Sessions == nil || b.Sessions.store == nil {
		return nil
	}
	return b.Sessions
}

// MCPInspector returns the harness's MCPInspector port, or a true nil interface when unset.
func (b *Harness) MCPInspector() MCPInspector {
	if b == nil || b.MCP == nil {
		return nil
	}
	return b.MCP
}

// Open wires host config, skills, MCP servers, and declarative security
// policy into a ready-to-use axle.Harness.
func Open(ctx context.Context, p Config) (*Harness, error) {
	sessionDir := ""
	if !p.DisableSession && p.Config.DataDir != "" {
		sessionDir = filepath.Join(p.Config.DataDir, "sessions")
	}
	skillDirs := axlecfg.DefaultSkillDirs(p.Cwd, p.SkillsDirs...)
	routerCfg := p.Config.RouterConfig(nil)
	if strings.TrimSpace(routerCfg.UserAgent) == "" && strings.TrimSpace(p.Version) != "" {
		routerCfg.UserAgent = "axle/" + strings.TrimSpace(p.Version)
	}
	router := provider.BuildRouter(routerCfg)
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
	}
	var staticTools []runtime.Tool
	if !p.DisableWorkspace && p.Config.SubAgent.IsEnabled() {
		subModel := strings.TrimSpace(p.Config.SubAgent.Model)
		if subModel == "" {
			subModel = strings.TrimSpace(p.Model)
		}
		subReasoning := runtime.ReasoningEffort(strings.TrimSpace(p.Config.SubAgent.Reasoning))
		subTool, err := axle.NewSubAgentTool(axle.SubAgentConfig{
			Name:        "subagent",
			Description: "Delegate a focused auxiliary subtask (such as codebase exploration, log analysis, or independent verification) to an isolated sub-agent with its own temporary writable workspace and read-only access to the project. Multiple subagent calls can run in parallel; only the concise final result is returned.",
			Provider:    router,
			Model:       subModel,
			Reasoning:   subReasoning,
			MaxSteps:    p.Config.SubAgent.MaxSteps,
		})
		if err != nil {
			return nil, err
		}
		staticTools = append(staticTools, subTool)
	}
	var mcpMgr *mcpclient.Manager
	var exts []runtime.Extension
	if mergedMCP := axlecfg.MergeMCPServers(p.Config.MCPServers, p.MCPServers); len(mergedMCP) > 0 {
		exts = append(exts, mcpclient.WithServers(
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
			Provider:     router,
			Reasoning:    p.Reasoning,
			Interceptors: p.ModelInterceptors,
		},
		Prompt: axle.PromptConfig{
			Instructions: p.Instructions,
		},
		Tools: axle.ToolsConfig{
			Static:           staticTools,
			Skills:           []runtime.SkillSource{skill.NewDirSource(skillDirs...)},
			QuestionPrompter: p.QuestionPrompter,
		},
		Workspace: wsCfg,
		Safety: axle.SafetyConfig{
			Mode:           p.PermissionMode,
			PolicyConfig:   p.Policy.Config,
			PathRules:      p.Policy.PathRules,
			Approver:       p.Approver,
			StopConditions: stopConds,
			MaxSteps:       p.MaxSteps,
			MaxTotalTokens: p.MaxTotalTokens,
		},
		Session: axle.SessionConfig{
			Dir:             sessionDir,
			AsyncCompaction: p.AsyncCompaction,
		},
		Sinks: sinks,
	}, exts...)
	if err != nil {
		return nil, err
	}
	jsonl, _ := h.Store.(*session.JSONLStore)
	return &Harness{
		Harness:  h,
		MCP:      mcpMgr,
		Sessions: NewSessionService(jsonl),
	}, nil
}
