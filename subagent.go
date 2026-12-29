package axle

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
)

const (
	// DefaultSubAgentMaxSteps caps sub-agent reasoning loops more tightly than the main agent.
	DefaultSubAgentMaxSteps = 16

	// DefaultSubAgentInstructions aliases prompt.DefaultSubAgentInstructions as the
	// canonical system identity and behavioral contract for isolated sub-agents.
	DefaultSubAgentInstructions = prompt.DefaultSubAgentInstructions
)

// SubAgentConfig configures an autonomous, isolated sub-agent exposed as a runtime.Tool.
//
// Sub-agents are positioned as parallel-safe auxiliary tools that isolate noisy
// exploration from the parent's context window and return only a distilled result:
//   - Zero interactive approval: Ask verdicts fail closed (Deny); ask_user and suspend are disabled.
//   - No nesting: sub-agents are structurally forbidden from invoking other sub-agents.
//   - Isolated ephemeral workspace: each invocation gets a fresh temporary directory cleaned up
//     automatically on return. Writes are strictly confined to the temp dir; reads default to
//     broad non-sensitive host access plus auto-inherited parent workspace read-only paths
//     (customize via PolicyConfig or PathRules using the same permission model as the main agent).
//   - Automatic observability & accounting: child events forward to the parent's EventSink as
//     runtime.EventSubAgent, and token usage rolls up into the parent's TotalUsage and MaxTotalTokens.
type SubAgentConfig struct {
	Name        string // tool name exposed to parent (default: "subagent")
	Description string // tool description shown to parent model

	// Model & Provider
	Model     string                  // e.g. "deepseek/deepseek-flash"; inferred from Router when empty
	Provider  runtime.Provider        // custom Provider or shared *Router (takes precedence over Router)
	Router    provider.RouterConfig   // built-in multi-provider configuration
	Reasoning runtime.ReasoningEffort // reasoning depth: ReasoningNone | ReasoningLow | ReasoningMedium (default) | ReasoningHigh | ReasoningMax

	// Instructions & Capabilities
	Instructions string                // optional role/domain specialization appended after DefaultSubAgentInstructions
	Tools        []runtime.Tool        // extra tools (sub-agent and interactive tools are stripped structurally)
	Skills       []runtime.SkillSource // lazy-loaded Agent Skills

	// Ephemeral Workspace (fresh temp dir per invocation, cleaned up automatically on return)
	//   - DisableWorkspace: true disables workspace tools, bash, and temp dir creation.
	//   - ReadOnlyPaths: additional host directories or files mounted read-only (zero copy).
	//   - CopyPaths: host directories or files copied into each invocation's temp workspace.
	//   - Files: in-memory files (relative path -> content) seeded into each invocation's temp workspace.
	DisableWorkspace bool
	ReadOnlyPaths    []string
	CopyPaths        []string
	Files            map[string][]byte

	// Guardrails & Policy (tighter defaults than the main agent; zero interactive approval)
	PolicyConfig   *permission.PolicyConfig // optional declarative policy override (Ask rules upgraded to Deny; defaults to permission.SubAgentPreset)
	PathRules      []permission.PathRule    // optional explicit path rules (Ask rules upgraded to Deny)
	MaxSteps       int                      // default: DefaultSubAgentMaxSteps (16)
	MaxTotalTokens int                      // optional per-invocation token cap (in addition to parent's MaxTotalTokens)
	MaxDuration    time.Duration            // optional per-invocation wall-clock cap
	Network        string                   // "" (default: "none") | "localhost" | "all"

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
// into Config.Tools or runtime.WithTools.
func NewSubAgentTool(cfg SubAgentConfig) (*SubAgentTool, error) {
	prov, _, model, contextWindow := resolveProviderAndModel(cfg.Provider, cfg.Router, cfg.Model)

	netMode := strings.TrimSpace(cfg.Network)
	if netMode != "" {
		if _, ok := agsh.ParseNetworkMode(netMode); !ok {
			return nil, fmt.Errorf("axle: invalid subagent network mode %q", cfg.Network)
		}
	}

	reasoning := runtime.DefaultReasoning
	if cfg.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(string(cfg.Reasoning))
		if !ok {
			return nil, fmt.Errorf("axle: invalid subagent reasoning effort %q (want none|low|medium|high|max)", cfg.Reasoning)
		}
		reasoning = parsed
	}
	cfg.Reasoning = reasoning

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
	// Outbound network access with bash enables external side effects, so only
	// mark the sub-agent tool as ReadOnly when network is disabled (default "none")
	// or workspace/bash is disabled, and all extra tools are read-only.
	effectiveNet := netMode
	if effectiveNet == "" && cfg.PolicyConfig != nil {
		effectiveNet = strings.TrimSpace(cfg.PolicyConfig.Sandbox.Network)
	}
	readOnly := cfg.DisableWorkspace || effectiveNet == "" || effectiveNet == "none"
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		sp := t.Spec()
		if sp.Annotations.SubAgent || sp.Annotations.Interactive {
			continue
		}
		if !sp.ReadOnly {
			readOnly = false
		}
		extraTools = append(extraTools, t)
	}

	if cfg.PolicyConfig != nil {
		cp := *cfg.PolicyConfig
		cfg.PolicyConfig = &cp
	}
	if len(cfg.PathRules) > 0 {
		cfg.PathRules = append([]permission.PathRule(nil), cfg.PathRules...)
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
			Annotations: runtime.ToolAnnotations{
				SubAgent:    true,
				Concurrency: runtime.ToolConcurrencyParallel,
			},
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"task": {"type": "string", "description": "Clear, self-contained task description for the sub-agent"},
					"context": {"type": "string", "description": "Optional background context, target paths, or constraints"}
				},
				"required": ["task"]
			}`),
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
	return t.addNormalizedPaths(&t.roPaths, "read-only", paths...)
}

// AddCopyPaths schedules additional host directories or files to be copied into
// each invocation's ephemeral temporary workspace.
func (t *SubAgentTool) AddCopyPaths(paths ...string) error {
	return t.addNormalizedPaths(&t.copyPaths, "copy", paths...)
}

func (t *SubAgentTool) addNormalizedPaths(dst *[]string, kind string, paths ...string) error {
	var normalized []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := normalizeHostPath(p)
		if err != nil {
			return fmt.Errorf("axle: subagent %s path %q: %w", kind, p, err)
		}
		normalized = append(normalized, abs)
	}
	if len(normalized) == 0 {
		return nil
	}
	t.mu.Lock()
	for _, abs := range normalized {
		if !slices.Contains(*dst, abs) {
			*dst = append(*dst, abs)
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

	// Automatically inherit the enclosing parent agent's workspace directories as
	// read-only reference paths so sub-agents know where the project lives and can
	// read it even when Path.DefaultRead is "deny" (writes remain strictly confined to tmpDir).
	var parentCwd string
	if pw, ok := runtime.ParentWorkspaceFromContext(ctx); ok {
		if c := strings.TrimSpace(pw.Cwd); c != "" {
			if abs, err := normalizeHostPath(c); err == nil {
				parentCwd = abs
				if !slices.Contains(roPaths, abs) {
					roPaths = append(roPaths, abs)
				}
			}
		}
		for _, extra := range append(append([]string(nil), pw.ExtraWritableDirs...), pw.ReadOnlyDirs...) {
			extra = strings.TrimSpace(extra)
			if extra == "" {
				continue
			}
			if abs, err := normalizeHostPath(extra); err == nil {
				if !slices.Contains(roPaths, abs) {
					roPaths = append(roPaths, abs)
				}
			}
		}
	}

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

	var defaultReadDeny bool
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

		subFC := normalizeSubAgentPolicyConfig(t.cfg.PolicyConfig, roPaths, t.network)
		defaultReadDeny = strings.EqualFold(strings.TrimSpace(subFC.Path.DefaultRead), string(runtime.PermissionDeny))
		wsAsm, err := assembleWorkspace(ctx, workspaceAssemblyParams{
			cwd:              tmpDir,
			readOnlyDirs:     roPaths,
			unrestrictedRead: true, // governed solely by PathGuard.DefaultRead()
			skills:           t.skills,
			safety: SafetyConfig{
				PolicyConfig: &subFC,
				PathRules:    t.cfg.PathRules,
				Approver:     runtime.DenyApprover(),
			},
		})
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent workspace: " + err.Error(), IsError: true}, nil
		}
		closeShell = wsAsm.closeShell
		tools = wsAsm.tools
		policy = subAgentPolicy(wsAsm.controller.Policy())
	} else {
		policy = subAgentPolicy(runtime.PermissionPolicyFunc(func(_ context.Context, _ runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}))
	}

	if len(t.extraTools) > 0 {
		tools = append(tools, t.extraTools...)
	}

	instructions := DefaultSubAgentInstructions
	if custom := strings.TrimSpace(t.cfg.Instructions); custom != "" {
		instructions += "\n\n" + custom
	}

	wsNote := formatSubAgentWorkspaceNote(tmpDir, parentCwd, copiedNames, seededNames, roPaths, defaultReadDeny)

	maxSteps := t.cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultSubAgentMaxSteps
	}

	// Apply caller AgentOptions first so sub-agent isolation, zero-approval
	// policy, and ephemeral session invariants cannot be silently overridden.
	var opts []runtime.Option
	if len(t.cfg.AgentOptions) > 0 {
		opts = append(opts, t.cfg.AgentOptions...)
	}
	opts = append(opts,
		runtime.WithProvider(t.prov),
		runtime.WithModel(t.model),
		runtime.WithContextWindow(t.contextWindow),
		runtime.WithReasoning(t.cfg.Reasoning),
		runtime.WithCwd(tmpDir),
		runtime.WithPromptComposer(prompt.SubAgentComposer()),
		runtime.WithInstructions(instructions),
		runtime.WithProjectContext(nil),
		runtime.WithCompactTrigger(session.ThresholdTrigger(0.80)),
		runtime.WithCompactor(&session.SummaryCompactor{}),
		runtime.WithTools(tools...),
		runtime.WithPermissionPolicy(policy),
		runtime.WithApprover(runtime.DenyApprover()),
		runtime.WithMaxSteps(maxSteps),
		runtime.WithSessionStore(session.NewMemoryStore()),
	)
	if wsNote != "" {
		opts = append(opts, runtime.WithRunReminders(runtime.RunReminderFunc(func(_ context.Context, _ runtime.RunState) (string, error) {
			return wsNote, nil
		})))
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
		if spec.Annotations.SubAgent {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "nested sub-agents are not allowed"}, nil
		}
		if spec.Annotations.Interactive {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "interactive tools are disabled inside sub-agents"}, nil
		}
		if spec.Annotations.Destructive {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "destructive tool is forbidden inside sub-agents: " + call.Name}, nil
		}
		return base.Evaluate(ctx, call, spec)
	}))
}

func normalizeSubAgentPolicyConfig(custom *permission.PolicyConfig, roPaths []string, network string) permission.PolicyConfig {
	var fc permission.PolicyConfig
	if custom == nil {
		fc = permission.SubAgentPreset(roPaths...)
	} else {
		fc = *custom
		if strings.EqualFold(strings.TrimSpace(fc.Command.Default), string(runtime.PermissionAsk)) {
			fc.Command.Default = string(runtime.PermissionDeny)
		}
		if strings.EqualFold(strings.TrimSpace(fc.Path.DefaultRead), string(runtime.PermissionAsk)) {
			fc.Path.DefaultRead = string(runtime.PermissionDeny)
		}
		if strings.EqualFold(strings.TrimSpace(fc.Path.DefaultWrite), string(runtime.PermissionAsk)) {
			fc.Path.DefaultWrite = string(runtime.PermissionDeny)
		}
		fc.Command.DenyCategories = append(append([]string(nil), fc.Command.DenyCategories...), fc.Command.AskCategories...)
		fc.Command.AskCategories = nil
		fc.Command.Deny = append(append([]string(nil), fc.Command.Deny...), fc.Command.Ask...)
		fc.Command.Ask = nil
		fc.Path.DenyRead = append(append([]string(nil), fc.Path.DenyRead...), fc.Path.AskRead...)
		fc.Path.AskRead = nil
		fc.Path.DenyWrite = append(append([]string(nil), fc.Path.DenyWrite...), fc.Path.AskWrite...)
		fc.Path.AskWrite = nil
		fc.Path.AllowRead = append([]string(nil), fc.Path.AllowRead...)
		for _, p := range roPaths {
			if !slices.Contains(fc.Path.AllowRead, p) {
				fc.Path.AllowRead = append(fc.Path.AllowRead, p)
			}
		}
		fc.Sandbox.DenyTempWrite = true
		if strings.TrimSpace(fc.Sandbox.Network) == "" {
			fc.Sandbox.Network = "none"
		}
	}
	if network != "" {
		fc.Sandbox.Network = network
	}
	return fc
}

func formatSubAgentWorkspaceNote(tmpDir, parentCwd string, copiedNames, seededNames, roPaths []string, defaultReadDeny bool) string {
	if tmpDir == "" && parentCwd == "" && len(roPaths) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<subagent-workspace>\n")
	if tmpDir != "" {
		sb.WriteString("Temporary scratch workspace (writable, discarded after this task): ")
		sb.WriteString(tmpDir)
		sb.WriteByte('\n')
	}
	if parentCwd != "" {
		sb.WriteString("Parent workspace (read-only reference, do not modify): ")
		sb.WriteString(parentCwd)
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
	var extraRO []string
	for _, p := range roPaths {
		if p != parentCwd {
			extraRO = append(extraRO, p)
		}
	}
	if len(extraRO) > 0 {
		sb.WriteString("Attached read-only reference paths (do not modify):\n")
		for _, p := range extraRO {
			sb.WriteString("- ")
			sb.WriteString(p)
			sb.WriteByte('\n')
		}
	}
	if !defaultReadDeny && tmpDir != "" {
		sb.WriteString("Read access: non-sensitive host paths are readable; writes are strictly confined to the temporary scratch workspace.\n")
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
