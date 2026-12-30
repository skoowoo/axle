package host

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/skoowoo/axle"
	axlecfg "github.com/skoowoo/axle/cmd/axle/internal/config"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/runtime"
	sessionstore "github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool/builtin"
)

// BuildRouter builds a configured llmprovider.Router with the host User-Agent.
func BuildRouter(cfg axlecfg.Config, version string) *llmprovider.Router {
	rc := cfg.RouterConfig(nil)
	if strings.TrimSpace(version) != "" {
		rc.UserAgent = "axle/" + strings.TrimSpace(version)
	}
	return llmprovider.BuildRouter(rc)
}

// Config describes how a host surface (CLI, TUI, ACP) opens an axle.Harness.
type Config struct {
	Version           string
	Config            axlecfg.Config
	Cwd               string
	DisableWorkspace  bool
	DisableSession    bool
	ExtraWritableDirs []string
	SkillsDirs        []string
	Model             string
	Reasoning         runtime.ReasoningEffort
	Rules             LoadedRules
	Instructions      string
	MCPServers        []mcpclient.ServerConfig
	Approver          runtime.Approver
	QuestionPrompter  builtin.QuestionPrompter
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
	skills   []skill.Source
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

// SkillSources returns the host skill catalog used by TUI skill cards.
func (b *Harness) SkillSources() []skill.Source {
	if b == nil {
		return nil
	}
	return b.skills
}

// Open wires host config, skills, MCP servers, and permission rules
// into a ready-to-use axle.Harness.
func Open(ctx context.Context, p Config) (*Harness, error) {
	sessionDir := ""
	if !p.DisableSession && p.Config.DataDir != "" {
		sessionDir = filepath.Join(p.Config.DataDir, "sessions")
	}
	skillDirs := axlecfg.DefaultSkillDirs(p.Cwd, p.SkillsDirs...)
	skillSrc := skill.NewDirSource(skillDirs...)
	routerCfg := p.Config.RouterConfig(nil)
	if strings.TrimSpace(routerCfg.UserAgent) == "" && strings.TrimSpace(p.Version) != "" {
		routerCfg.UserAgent = "axle/" + strings.TrimSpace(p.Version)
	}
	router := llmprovider.BuildRouter(routerCfg)
	maxSteps := p.MaxSteps
	if maxSteps <= 0 {
		maxSteps = policy.DefaultMaxSteps
	}
	guards := []runtime.LoopPolicy{
		policy.MaxSteps(maxSteps),
		policy.RepeatFail(policy.DefaultRepeatFailLimit),
	}
	if p.MaxTotalTokens > 0 {
		guards = append(guards, policy.MaxTotalTokens(p.MaxTotalTokens))
	}
	if p.Timeout > 0 {
		guards = append(guards, policy.MaxDuration(p.Timeout))
	}
	wsCfg := axle.WorkspaceConfig{
		Cwd:              p.Cwd,
		DisableWorkspace: p.DisableWorkspace,
	}
	if !p.DisableWorkspace {
		wsCfg.ExtraWritableDirs = p.ExtraWritableDirs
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
			LLMProvider: router,
			Model:       subModel,
			Reasoning:   subReasoning,
			MaxSteps:    p.Config.SubAgent.MaxSteps,
		})
		if err != nil {
			return nil, err
		}
		staticTools = append(staticTools, subTool)
	}
	if p.QuestionPrompter != nil {
		staticTools = append(staticTools, builtin.NewAskUserTool(p.QuestionPrompter))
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
	var sinks []runtime.EventSink
	if p.Sink != nil {
		sinks = []runtime.EventSink{p.Sink}
	}
	h, err := axle.Open(ctx, axle.Config{
		Model: axle.ModelConfig{
			Model:        p.Model,
			LLMProvider:  router,
			Reasoning:    p.Reasoning,
			Interceptors: p.ModelInterceptors,
		},
		Prompt: axle.PromptConfig{
			Instructions: p.Instructions,
		},
		Tools: axle.ToolsConfig{
			Static: staticTools,
		},
		Skills:    axle.SkillsConfig{Sources: []skill.Source{skillSrc}},
		Workspace: wsCfg,
		Permission: axle.PermissionConfig{
			Rules:    p.Rules.Rules,
			Approver: p.Approver,
		},
		Policies: axle.PolicyConfig{Chain: policy.WithGuards(guards...)},
		Session: axle.SessionConfig{
			Dir:             sessionDir,
			AsyncCompaction: p.AsyncCompaction,
		},
		Sinks: sinks,
	}, exts...)
	if err != nil {
		return nil, err
	}
	var catalog sessionstore.Catalog
	if c, ok := h.Store.(sessionstore.Catalog); ok {
		catalog = c
	}
	return &Harness{
		Harness:  h,
		MCP:      mcpMgr,
		Sessions: NewSessionService(catalog),
		skills:   []skill.Source{skillSrc},
	}, nil
}
