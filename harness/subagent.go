package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/provider"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

const (
	// DefaultSubAgentMaxSteps caps sub-agent reasoning loops more tightly than the main agent.
	DefaultSubAgentMaxSteps = 16

	// DefaultSubAgentInstructions guides autonomous sub-agents to work independently
	// inside their isolated temporary workspace and return concise findings.
	DefaultSubAgentInstructions = "You are an autonomous sub-agent executing a focused, non-interactive subtask.\n" +
		"- Work independently without asking the user questions or requesting approval.\n" +
		"- Your workspace is an isolated temporary directory that is discarded when you finish; any attached reference paths are read-only.\n" +
		"- Return only a clear, concise final result for the parent agent."
)

// SubAgentConfig configures an autonomous, isolated sub-agent exposed as a runtime.Tool.
//
// Sub-agents are positioned for non-main-flow, harmless or low-harm delegated work:
//   - Zero interactive approval: Ask verdicts fail closed (Deny); ask_user and suspend are disabled.
//   - No nesting: sub-agents are structurally forbidden from invoking other sub-agents.
//   - Isolated ephemeral workspace: each invocation gets a fresh temporary directory cleaned up
//     automatically on return, with optional read-only host paths mounted and optional host
//     files/directories or in-memory files seeded inside.
//   - Automatic observability & accounting: child events forward to the parent's EventSink as
//     runtime.EventSubAgent, and token usage rolls up into the parent's TotalUsage and MaxTotalTokens.
type SubAgentConfig struct {
	Name        string // tool name exposed to parent (default: "subagent")
	Description string // tool description shown to parent model

	// Model & Provider
	Model     string                // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	Provider  runtime.Provider      // custom Provider/Router (takes precedence over Router)
	Router    provider.RouterConfig // built-in multi-provider configuration
	Reasoning runtime.ReasoningEffort

	// Instructions & Capabilities
	Instructions string                // replaces DefaultSubAgentInstructions when non-empty
	Tools        []runtime.Tool        // extra tools (sub-agent and interactive tools are stripped structurally)
	Skills       []runtime.SkillSource // lazy-loaded Agent Skills

	// Ephemeral Workspace (fresh temp dir per invocation, cleaned up automatically on return)
	//   - DisableWorkspace: true disables workspace tools, bash, and temp dir creation.
	//   - DisableBash: true keeps file tools (read/glob/grep/write/edit) but disables bash.
	//   - ReadOnlyPaths: host directories or files mounted read-only (zero copy, cannot be modified).
	//   - CopyPaths: host directories or files copied into each invocation's temp workspace.
	//   - Files: in-memory files (relative path -> content) seeded into each invocation's temp workspace.
	DisableWorkspace bool
	DisableBash      bool
	ReadOnlyPaths    []string
	CopyPaths        []string
	Files            map[string][]byte

	// Guardrails (tighter defaults than the main agent; zero interactive approval)
	MaxSteps       int           // default: DefaultSubAgentMaxSteps (16)
	MaxTotalTokens int           // optional per-invocation token cap (in addition to parent's MaxTotalTokens)
	MaxDuration    time.Duration // optional per-invocation wall-clock cap
	Network        string        // "" (default: "none") | "localhost" | "all"

	AgentOptions []runtime.Option
}

// SubAgentTool is an autonomous, workspace-isolated sub-agent implementing runtime.Tool.
// Callers may attach additional read-only paths, copied host paths, or seeded in-memory
// files at any time via AddReadOnlyPaths, AddCopyPaths, and AddFile.
type SubAgentTool struct {
	cfg           SubAgentConfig
	spec          runtime.ToolSpec
	prov          runtime.Provider
	model         string
	contextWindow int
	network       string
	skills        []runtime.SkillSource
	extraTools    []runtime.Tool

	mu        sync.RWMutex
	roPaths   []string
	copyPaths []string
	files     map[string][]byte
}

// NewSubAgentTool validates cfg and returns an autonomous sub-agent tool ready to pass
// into harness.Config.Tools or runtime.WithTools.
func NewSubAgentTool(cfg SubAgentConfig) (*SubAgentTool, error) {
	prov := cfg.Provider
	var router *provider.Router
	if prov == nil {
		router = provider.BuildRouter(cfg.Router)
		prov = router
	} else if r, ok := cfg.Provider.(*provider.Router); ok {
		router = r
	}
	if prov == nil {
		return nil, errors.New("axle: subagent provider is required")
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" || model == "default" {
		model = strings.TrimSpace(cfg.Router.DefaultModel)
	}
	if model == "" || model == "default" {
		model = cfg.Router.InferDefaultModel()
	}
	contextWindow := 200_000
	if router != nil && model != "" {
		if info, ok := router.LookupPresetModel(model); ok && info.ContextWindow > 0 {
			contextWindow = info.ContextWindow
		}
	}

	netMode := strings.TrimSpace(cfg.Network)
	if netMode != "" {
		if _, ok := agsh.ParseNetworkMode(netMode); !ok {
			return nil, fmt.Errorf("axle: invalid subagent network mode %q", cfg.Network)
		}
	}

	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "subagent"
	}
	desc := strings.TrimSpace(cfg.Description)
	if desc == "" {
		desc = "Delegate a focused, low-harm subtask to an isolated autonomous sub-agent and return only its concise final result."
	}

	var skills []runtime.SkillSource
	for _, s := range cfg.Skills {
		if s != nil {
			skills = append(skills, s)
		}
	}

	// Filter out nested sub-agents and interactive tools upfront (runtime also enforces structurally).
	var extraTools []runtime.Tool
	readOnly := true
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		sp := t.Spec()
		if runtime.IsSubAgentTool(sp) || runtime.IsInteractiveTool(sp) {
			continue
		}
		if !sp.ReadOnly {
			readOnly = false
		}
		extraTools = append(extraTools, t)
	}

	st := &SubAgentTool{
		cfg:           cfg,
		prov:          prov,
		model:         model,
		contextWindow: contextWindow,
		network:       netMode,
		skills:        skills,
		extraTools:    extraTools,
		files:         map[string][]byte{},
		spec: runtime.ToolSpec{
			Name:        name,
			Description: desc,
			ReadOnly:    readOnly,
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"task": {"type": "string", "description": "Clear, self-contained task description for the sub-agent"},
					"context": {"type": "string", "description": "Optional background context or constraints"}
				},
				"required": ["task"]
			}`),
			Meta: map[string]any{runtime.MetaKeySubAgent: true},
		},
	}

	if err := st.AddReadOnlyPaths(cfg.ReadOnlyPaths...); err != nil {
		return nil, err
	}
	if err := st.AddCopyPaths(cfg.CopyPaths...); err != nil {
		return nil, err
	}
	for rel, data := range cfg.Files {
		if err := st.AddFile(rel, data); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (t *SubAgentTool) Spec() runtime.ToolSpec { return t.spec }

// AddReadOnlyPaths mounts additional host directories or files read-only into
// future invocations of this sub-agent (zero copy; writes are denied).
func (t *SubAgentTool) AddReadOnlyPaths(paths ...string) error {
	var normalized []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := normalizeHostPath(p)
		if err != nil {
			return fmt.Errorf("axle: subagent read-only path %q: %w", p, err)
		}
		normalized = append(normalized, abs)
	}
	if len(normalized) == 0 {
		return nil
	}
	t.mu.Lock()
	for _, abs := range normalized {
		if !slices.Contains(t.roPaths, abs) {
			t.roPaths = append(t.roPaths, abs)
		}
	}
	t.mu.Unlock()
	return nil
}

// AddCopyPaths schedules additional host directories or files to be copied into
// each invocation's ephemeral temporary workspace.
func (t *SubAgentTool) AddCopyPaths(paths ...string) error {
	var normalized []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := normalizeHostPath(p)
		if err != nil {
			return fmt.Errorf("axle: subagent copy path %q: %w", p, err)
		}
		normalized = append(normalized, abs)
	}
	if len(normalized) == 0 {
		return nil
	}
	t.mu.Lock()
	for _, abs := range normalized {
		if !slices.Contains(t.copyPaths, abs) {
			t.copyPaths = append(t.copyPaths, abs)
		}
	}
	t.mu.Unlock()
	return nil
}

// AddFile seeds an in-memory file at relPath inside each invocation's ephemeral
// temporary workspace. relPath must be a clean relative path that does not escape the workspace.
func (t *SubAgentTool) AddFile(relPath string, data []byte) error {
	clean, err := validateSubAgentRelPath(relPath)
	if err != nil {
		return fmt.Errorf("axle: subagent file %q: %w", relPath, err)
	}
	cp := append([]byte(nil), data...)
	t.mu.Lock()
	t.files[clean] = cp
	t.mu.Unlock()
	return nil
}

func (t *SubAgentTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	if runtime.InSubAgent(ctx) {
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       t.spec.Name,
			Content:    "nested sub-agents are not allowed",
			IsError:    true,
		}, nil
	}

	// Validate arguments before creating any temporary workspace on disk.
	var in struct {
		Task string `json:"task"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	if strings.TrimSpace(in.Task) == "" {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "task is required", IsError: true}, nil
	}

	t.mu.RLock()
	roPaths := append([]string(nil), t.roPaths...)
	copyPaths := append([]string(nil), t.copyPaths...)
	files := make(map[string][]byte, len(t.files))
	for k, v := range t.files {
		files[k] = append([]byte(nil), v...)
	}
	t.mu.RUnlock()

	var tmpDir string
	var closeShell func() error
	defer func() {
		if closeShell != nil {
			_ = closeShell()
		}
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	var tools []runtime.Tool
	var copiedNames []string
	var seededNames []string
	var policy runtime.PermissionPolicy
	permHint := "subagent-autonomous"

	if !t.cfg.DisableWorkspace {
		dir, err := os.MkdirTemp("", "axle-sub-*")
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "create temp workspace: " + err.Error(), IsError: true}, nil
		}
		if resolved, rerr := filepath.EvalSymlinks(dir); rerr == nil {
			dir = filepath.Clean(resolved)
		}
		tmpDir = dir

		copiedNames, err = populateSubAgentCopies(tmpDir, copyPaths)
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "populate workspace copies: " + err.Error(), IsError: true}, nil
		}
		seededNames, err = populateSubAgentFiles(tmpDir, files)
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "populate workspace files: " + err.Error(), IsError: true}, nil
		}

		effectiveRO := append([]string(nil), roPaths...)
		for _, src := range t.skills {
			effectiveRO = append(effectiveRO, skillDirsFromSource(ctx, src)...)
		}

		subFC := workspace.SubAgentAgshFileConfig(effectiveRO...)
		if t.network != "" {
			subFC.Sandbox.Network = t.network
		}

		var bashExec workspace.Exec
		var polEng agsh.PolicyEngine
		var pathGuard *agsh.PathGuard

		if !t.cfg.DisableBash {
			agExec, err := workspace.NewAgshExec(workspace.AgshConfig{
				FileConfig: &subFC,
				DefaultCwd: tmpDir,
			})
			if err != nil {
				return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent shell: " + err.Error(), IsError: true}, nil
			}
			closeShell = agExec.Close
			bashExec = agExec
			polEng = agExec.Policy()
			pathGuard = agExec.PathGuard()
		} else {
			_, eng, err := subFC.BuildConfig(tmpDir, "")
			if err != nil {
				return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent policy: " + err.Error(), IsError: true}, nil
			}
			polEng = eng
			pathGuard = eng.PathGuard()
		}

		localFS := workspace.NewLocalFS(tmpDir)
		if len(effectiveRO) > 0 {
			localFS.WithReadOnlyDirs(effectiveRO...)
		}
		if pathGuard != nil {
			localFS.WithPathGuard(pathGuard)
		}

		tools = tool.DefaultBuiltins(localFS, bashExec)
		policy = subAgentPolicy(permission.DenyOnAsk(permission.NewAgshPolicy(polEng, tmpDir)))
	} else {
		policy = subAgentPolicy(runtime.PermissionPolicyFunc(func(_ context.Context, _ runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}))
	}

	if len(t.extraTools) > 0 {
		tools = append(tools, t.extraTools...)
	}

	instructions := strings.TrimSpace(t.cfg.Instructions)
	if instructions == "" {
		instructions = DefaultSubAgentInstructions
	}
	if wsNote := formatSubAgentWorkspaceNote(tmpDir, copiedNames, seededNames, roPaths); wsNote != "" {
		instructions += "\n\n" + wsNote
	}

	maxSteps := t.cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultSubAgentMaxSteps
	}

	opts := []runtime.Option{
		runtime.WithProvider(t.prov),
		runtime.WithModel(t.model),
		runtime.WithContextWindow(t.contextWindow),
		runtime.WithReasoning(t.cfg.Reasoning),
		runtime.WithCwd(tmpDir),
		runtime.WithPromptComposer(prompt.NewComposer()),
		runtime.WithInstructions(instructions),
		runtime.WithProjectContext(nil),
		runtime.WithTools(tools...),
		runtime.WithPermissionPolicy(policy),
		runtime.WithPermissionModeHint(permHint),
		runtime.WithMaxSteps(maxSteps),
		runtime.WithSessionStore(session.NewMemoryStore()),
	}
	if t.cfg.MaxTotalTokens > 0 {
		opts = append(opts, runtime.WithMaxTotalTokens(t.cfg.MaxTotalTokens))
	}
	if t.cfg.MaxDuration > 0 {
		opts = append(opts, runtime.WithStopConditions(runtime.MaxDuration(t.cfg.MaxDuration)))
	}
	if len(t.skills) > 0 {
		opts = append(opts,
			runtime.WithSkillSources(t.skills...),
			runtime.WithToolSources(skill.NewToolSource(t.skills...)),
		)
	}
	if len(t.cfg.AgentOptions) > 0 {
		opts = append(opts, t.cfg.AgentOptions...)
	}

	ag, err := runtime.New(opts...)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent: " + err.Error(), IsError: true}, nil
	}

	delegate, err := tool.NewSubAgentTool(t.spec.Name, t.spec.Description, ag, t.spec.ReadOnly)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: err.Error(), IsError: true}, nil
	}
	return delegate.Execute(ctx, call)
}

func subAgentPolicy(base runtime.PermissionPolicy) runtime.PermissionPolicy {
	return permission.DenyOnAsk(runtime.PermissionPolicyFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if runtime.IsSubAgentTool(spec) {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "nested sub-agents are not allowed"}, nil
		}
		if runtime.IsInteractiveTool(spec) {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "interactive tools are disabled inside sub-agents"}, nil
		}
		if spec.Meta != nil {
			if destructive, _ := spec.Meta["destructiveHint"].(bool); destructive {
				return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "destructive tool is forbidden inside sub-agents: " + call.Name}, nil
			}
		}
		return base.Evaluate(ctx, call, spec)
	}))
}

func formatSubAgentWorkspaceNote(tmpDir string, copiedNames, seededNames, roPaths []string) string {
	if tmpDir == "" && len(roPaths) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<subagent-workspace>\n")
	if tmpDir != "" {
		sb.WriteString("Temporary scratch workspace (writable, discarded after this task): ")
		sb.WriteString(tmpDir)
		sb.WriteByte('\n')
	}
	if len(copiedNames) > 0 {
		sb.WriteString("Copied into workspace root: ")
		sb.WriteString(strings.Join(copiedNames, ", "))
		sb.WriteByte('\n')
	}
	if len(seededNames) > 0 {
		sb.WriteString("Seeded files in workspace: ")
		sb.WriteString(strings.Join(seededNames, ", "))
		sb.WriteByte('\n')
	}
	if len(roPaths) > 0 {
		sb.WriteString("Attached read-only reference paths (do not modify):\n")
		for _, p := range roPaths {
			sb.WriteString("- ")
			sb.WriteString(p)
			sb.WriteByte('\n')
		}
	}
	sb.WriteString("</subagent-workspace>")
	return sb.String()
}

func normalizeHostPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return filepath.Clean(resolved), nil
	}
	return abs, nil
}

func validateSubAgentRelPath(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("path must not be empty")
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("path must be relative")
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes workspace")
	}
	return clean, nil
}

func populateSubAgentCopies(tmpDir string, copyPaths []string) ([]string, error) {
	if len(copyPaths) == 0 {
		return nil, nil
	}
	usedNames := map[string]struct{}{}
	var names []string
	for _, src := range copyPaths {
		info, err := os.Stat(src)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", src, err)
		}
		base := filepath.Base(src)
		if _, exists := usedNames[base]; exists {
			return nil, fmt.Errorf("duplicate workspace copy name %q", base)
		}
		usedNames[base] = struct{}{}
		dst := filepath.Join(tmpDir, base)
		if info.IsDir() {
			if err := copyDirInto(src, dst); err != nil {
				return nil, err
			}
			names = append(names, base+"/")
		} else {
			if err := copyFileInto(src, dst, info.Mode()); err != nil {
				return nil, err
			}
			names = append(names, base)
		}
	}
	slices.Sort(names)
	return names, nil
}

func populateSubAgentFiles(tmpDir string, files map[string][]byte) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rel := range keys {
		dst := filepath.Join(tmpDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, files[rel], 0o644); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func copyDirInto(srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == srcRoot {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		// Skip symlinks inside copied trees to prevent escaping srcRoot.
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFileInto(path, dst, info.Mode())
	})
}

func copyFileInto(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	perm := mode.Perm() | 0o600 // ensure sub-agent can edit its own scratch copy
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
