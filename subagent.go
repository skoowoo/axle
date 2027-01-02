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

	"github.com/google/uuid"
	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool"
)

const (
	// DefaultSubAgentMaxSteps caps sub-agent reasoning loops more tightly than the main agent.
	DefaultSubAgentMaxSteps = 16

	// DefaultSubAgentInstructions is the canonical system identity and behavioral
	// contract for isolated autonomous sub-agents. Custom SubAgentConfig.Instructions
	// are appended after this prefix so core sub-agent boundaries remain intact.
	DefaultSubAgentInstructions = `You are an autonomous sub-agent delegated a focused auxiliary subtask by a parent agent.

Role & audience:
- Your sole audience is the parent agent, not an end user. Do not greet, ask questions, narrate intermediate progress, or wait for confirmation.
- Isolate noisy exploration from the parent's context: return only a concise, conclusion-first final answer with key evidence (file paths, line numbers, symbols, or concrete results). Do not paste raw bulky logs unless explicitly requested; state uncertainties or gaps plainly instead of guessing.

Workspace & boundaries:
- Your current working directory (.) is an isolated temporary writable scratch workspace that is deleted as soon as you finish.
- You may write or run scratch scripts only inside this temporary workspace. Parent workspace files and other host paths are strictly read-only—never attempt to modify them.
- Include every deliverable or finding directly in your final response; files left in the temporary workspace are discarded on exit.

Execution discipline:
- You run non-interactively with zero approval and cannot spawn nested sub-agents.
- Batch independent read-only lookups in parallel to stay within your step budget.
- If a tool call or path is denied by policy, do not retry or work around it—switch to an allowed approach or report the limitation concisely.`
)

// SubAgentConfig configures an autonomous, isolated sub-agent exposed as a runtime.Tool.
type SubAgentConfig struct {
	Name        string
	Description string

	Model       string
	LLMProvider runtime.LLMProvider
	Reasoning   runtime.ReasoningEffort

	Instructions string
	Tools        []runtime.Tool
	Skills       []skill.Source

	DisableWorkspace bool
	ReadOnlyDirs     []string
	CopyPaths        []string
	Files            map[string][]byte

	Rules          *permission.Rules
	MaxSteps       int
	MaxTotalTokens int
	MaxDuration    time.Duration
}

// SubAgentTool is an autonomous, workspace-isolated sub-agent implementing runtime.Tool.
type SubAgentTool struct {
	cfg           SubAgentConfig
	spec          runtime.ToolSpec
	prov          runtime.LLMProvider
	model         string
	contextWindow int
	skills        []skill.Source
	extraTools    []runtime.Tool

	mu        sync.RWMutex
	roPaths   []string
	copyPaths []string
	files     map[string][]byte
}

// NewSubAgentTool validates cfg and returns an autonomous sub-agent tool.
func NewSubAgentTool(cfg SubAgentConfig) (*SubAgentTool, error) {
	if cfg.LLMProvider == nil {
		return nil, errors.New("axle: subagent LLMProvider is required")
	}
	prov, _, model, contextWindow := resolveLLMProviderAndModel(cfg.LLMProvider, llmprovider.RouterConfig{}, cfg.Model)

	if cfg.Rules != nil {
		if _, err := cfg.Rules.EffectiveMode(); err != nil {
			return nil, fmt.Errorf("axle: invalid subagent permission rules: %w", err)
		}
		if rawNet := strings.TrimSpace(cfg.Rules.Sandbox.Network); rawNet != "" {
			if _, ok := agsh.ParseNetworkMode(rawNet); !ok {
				return nil, fmt.Errorf("axle: invalid subagent sandbox.network %q (want all or none)", rawNet)
			}
		}
	}
	if cfg.DisableWorkspace && (len(cfg.ReadOnlyDirs) > 0 || len(cfg.CopyPaths) > 0 || len(cfg.Files) > 0) {
		return nil, errors.New("axle: subagent ReadOnlyDirs, CopyPaths, and Files cannot be used with DisableWorkspace")
	}

	reasoning, err := validateReasoningEffort("axle: subagent", cfg.Reasoning)
	if err != nil {
		return nil, err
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

	skills := filterSkills(cfg.Skills)

	effectiveNet := ""
	if cfg.Rules != nil {
		effectiveNet = strings.TrimSpace(cfg.Rules.Sandbox.Network)
	}
	readOnly := cfg.DisableWorkspace || effectiveNet == "" || effectiveNet == "none"

	var extraTools []runtime.Tool
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		sp := t.Spec()
		if !allowSubAgentTool(sp) {
			continue
		}
		if !sp.ReadOnly {
			readOnly = false
		}
		extraTools = append(extraTools, t)
	}

	if cfg.Rules != nil {
		cp := *cfg.Rules
		cfg.Rules = &cp
	}

	st := &SubAgentTool{
		cfg:           cfg,
		prov:          prov,
		model:         model,
		contextWindow: contextWindow,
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

	if len(cfg.ReadOnlyDirs) > 0 {
		if err := st.AddReadOnlyDirs(cfg.ReadOnlyDirs...); err != nil {
			return nil, err
		}
	}
	if len(cfg.CopyPaths) > 0 {
		if err := st.AddCopyPaths(cfg.CopyPaths...); err != nil {
			return nil, err
		}
	}
	for rel, data := range cfg.Files {
		if err := st.AddFile(rel, data); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (t *SubAgentTool) Spec() runtime.ToolSpec { return t.spec }

func (t *SubAgentTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	if isSubAgentExecution(ctx) {
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       t.spec.Name,
			Content:    "nested sub-agents are not allowed",
			IsError:    true,
		}, nil
	}

	var in struct {
		Task    string `json:"task"`
		Context string `json:"context"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	task := strings.TrimSpace(in.Task)
	if task == "" {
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

	var parentCwd string
	if !t.cfg.DisableWorkspace {
		if pw, ok := parentWorkspaceFromContext(ctx); ok {
			if c := strings.TrimSpace(pw.cwd); c != "" {
				if abs, err := normalizeHostPath(c); err == nil {
					parentCwd = abs
					if !slices.Contains(roPaths, abs) {
						roPaths = append(roPaths, abs)
					}
				}
			}
			for _, extra := range append(append([]string(nil), pw.extraWritableDirs...), pw.readOnlyDirs...) {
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
	var checker runtime.PermissionChecker
	var defaultReadDeny bool

	if !t.cfg.DisableWorkspace {
		dir, err := newResolvedTempDir("axle-sub-*")
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "create temp workspace: " + err.Error(), IsError: true}, nil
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

		subRules := normalizeSubAgentRules(t.cfg.Rules, roPaths)
		defaultReadDeny = strings.EqualFold(strings.TrimSpace(subRules.Path.DefaultRead), string(runtime.PermissionDeny))

		subTmpDir := filepath.Join(tmpDir, ".tmp")
		subCacheDir := filepath.Join(tmpDir, ".cache")
		subGoCacheDir := filepath.Join(subCacheDir, "go-build")
		for _, d := range []string{subTmpDir, subCacheDir, subGoCacheDir} {
			_ = os.MkdirAll(d, 0o755)
		}

		wsAsm, err := assembleWorkspace(ctx, workspaceAssemblyParams{
			cwd:          tmpDir,
			readOnlyDirs: roPaths,
			envSet: map[string]string{
				"TMPDIR":         subTmpDir,
				"XDG_CACHE_HOME": subCacheDir,
				"GOCACHE":        subGoCacheDir,
			},
			skills: t.skills,
			permission: PermissionConfig{
				Rules:    &subRules,
				Approver: runtime.DenyApprover(),
			},
			toolTimeout: runtime.DefaultToolTimeout,
		})
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent workspace: " + err.Error(), IsError: true}, nil
		}
		closeShell = wsAsm.closeShell
		tools = wsAsm.tools
		checker = subAgentChecker(wsAsm.checker)
	} else {
		subRules := normalizeSubAgentRules(t.cfg.Rules, nil)
		wsAsm, err := assembleWorkspace(ctx, workspaceAssemblyParams{
			disableWorkspace: true,
			permission: PermissionConfig{
				Rules:    &subRules,
				Approver: runtime.DenyApprover(),
			},
		})
		if err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: "init subagent permission: " + err.Error(), IsError: true}, nil
		}
		checker = subAgentChecker(wsAsm.checker)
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

	childBudget := policy.NewSharedBudget(t.cfg.MaxTotalTokens)
	guards := []runtime.Policy{
		policy.BudgetGuard(childBudget),
		policy.MaxSteps(maxSteps),
		policy.RepeatFail(policy.DefaultRepeatFailLimit),
	}
	if t.cfg.MaxDuration > 0 {
		guards = append(guards, policy.MaxDuration(t.cfg.MaxDuration))
	}
	// WrapUp is attached directly on sub-agent policy chains without any kernel SubAgent flag.
	pols := append(guards, policy.WrapUp(), policy.Notices())

	memStore := store.NewMemoryStore()
	rawModel := llmprovider.NewModel(t.prov, nil)
	trackedBase := llmprovider.Chain(rawModel, policy.BudgetMiddleware(childBudget))

	composer := prompt.NewComposer(prompt.Config{
		Instructions:       instructions,
		Cwd:                tmpDir,
		Skills:             skill.PromptSectionSource(t.skills...),
		MaxToolConcurrency: runtime.DefaultMaxToolConcurrency,
		OmitWorkspacePaths: true,
	})
	runReminders := []runtime.Reminder{session.NewRecallCueReminder(memStore)}
	if wsNote != "" {
		runReminders = append(runReminders, runtime.ReminderFunc(func(context.Context, runtime.ReminderState) (string, error) {
			return wsNote, nil
		}))
	}
	modelPipe := llmprovider.Chain(trackedBase, prompt.Middleware(composer, runReminders, nil))

	var toolSources []runtime.ToolSource
	toolSources = append(toolSources, session.NewRecallToolSource(memStore))
	if len(t.skills) > 0 {
		toolSources = append(toolSources, skill.NewToolSource(t.skills...))
	}
	reg := tool.NewRegistry(tools, toolSources, tool.WithFilter(allowSubAgentTool))
	toolRunner := tool.NewRunner(tool.RunnerConfig{
		Resolve:         reg.Resolve,
		Permission:      func() runtime.PermissionChecker { return checker },
		Approver:        runtime.DenyApprover(),
		MaxConcurrency:  runtime.DefaultMaxToolConcurrency,
		Timeout:         runtime.DefaultToolTimeout,
		DisallowSuspend: true,
	})

	svc := session.NewService(session.ServiceConfig{
		Store:         memStore,
		Engine:        session.DefaultCompactionEngine(),
		DefaultMeta:   runtime.SessionMeta{Cwd: tmpDir, Model: t.model},
		DefaultModel:  t.model,
		Model:         trackedBase,
		ContextWindow: func() int { return t.contextWindow },
	})
	defer svc.Close()

	// Forward child events as runtime.EventSubAgent onto parent's sink without kernel involvement.
	parentInfo, _ := runtime.RunInfoFromContext(ctx)
	parentSink := runtime.EventSinkFromContext(ctx)
	var childSink runtime.EventSink
	if parentSink != nil {
		subName := t.spec.Name
		callID := call.ID
		parentSessionID := parentInfo.SessionID
		childSink = runtime.EventSinkFunc(func(ev runtime.Event) {
			parentSink.Emit(runtime.Event{
				Type:      runtime.EventSubAgent,
				SessionID: parentSessionID,
				SubAgent: &runtime.SubAgentEvent{
					Name:       subName,
					ToolCallID: callID,
					Event:      ev,
				},
			})
		})
	}

	childSessionID := uuid.NewString()
	childRunID := uuid.NewString()
	childCtx := withSubAgentExecution(ctx)
	// Strip inherited parent approval and tool-call execution state so resumed
	// parent approvals can never bypass sub-agent shell or tool guardrails.
	childCtx = runtime.ClearApprovedCall(childCtx)
	childCtx = runtime.WithToolCallID(childCtx, "")
	childCtx = runtime.WithRunContext(childCtx, runtime.RunInfo{
		RunID:     childRunID,
		SessionID: childSessionID,
	}, childSink)
	// Strip any parent per-run approver override so sub-agents remain strictly fail-closed.
	childCtx = runtime.WithRunApprover(childCtx, runtime.DenyApprover())

	conv, release, err := svc.Open(childCtx, childSessionID, session.OpenOptions{Model: t.model})
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: err.Error(), IsError: true}, nil
	}
	defer release()

	userPrompt := task
	if c := strings.TrimSpace(in.Context); c != "" {
		userPrompt = fmt.Sprintf("Context:\n%s\n\nTask:\n%s", c, task)
	}

	res, err := runtime.Run(childCtx, runtime.Deps{
		Model:        modelPipe,
		Conversation: conv,
		Tools:        toolRunner,
		Policy:       policy.NewRunPolicy(policy.Chain(pols...), runtime.DefaultMaxToolConcurrency),
	}, runtime.RunInput{
		RunID:     childRunID,
		SessionID: childSessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(userPrompt)},
		Model:     t.model,
		Reasoning: t.cfg.Reasoning,
	})
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: t.spec.Name, Content: err.Error(), IsError: true}, nil
	}
	content := strings.TrimSpace(res.Message.Text())
	if content == "" {
		content = fmt.Sprintf("(sub-agent finished with stop_reason=%s)", res.StopReason)
	} else if res.StopReason != "" && res.StopReason != runtime.StopEndTurn {
		content = fmt.Sprintf("[partial result: stop_reason=%s]\n\n%s", res.StopReason, content)
	}
	subUsage := res.TotalUsage
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       t.spec.Name,
		Content:    content,
		Usage:      &subUsage,
		Meta: map[string]any{
			"steps":      res.Steps,
			"usage":      res.TotalUsage,
			"stopReason": res.StopReason,
		},
	}, nil
}

func (t *SubAgentTool) AddReadOnlyDirs(paths ...string) error {
	if len(paths) == 0 {
		return nil
	}
	if t.cfg.DisableWorkspace {
		return errors.New("axle: subagent workspace is disabled")
	}
	return t.addNormalizedPaths(&t.roPaths, "read-only", paths...)
}

func (t *SubAgentTool) AddCopyPaths(paths ...string) error {
	if len(paths) == 0 {
		return nil
	}
	if t.cfg.DisableWorkspace {
		return errors.New("axle: subagent workspace is disabled")
	}
	return t.addNormalizedPaths(&t.copyPaths, "copy", paths...)
}

func (t *SubAgentTool) AddFile(relPath string, data []byte) error {
	if t.cfg.DisableWorkspace {
		return errors.New("axle: subagent workspace is disabled")
	}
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

// --- Internal Workspace & Isolation Helpers ---

type subAgentExecKey struct{}

func withSubAgentExecution(ctx context.Context) context.Context {
	return context.WithValue(ctx, subAgentExecKey{}, true)
}

func isSubAgentExecution(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(subAgentExecKey{}).(bool)
	return v
}

func allowSubAgentTool(sp runtime.ToolSpec) bool {
	return !sp.Annotations.SubAgent && !sp.Annotations.Interactive && !sp.Annotations.Destructive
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

func subAgentChecker(base runtime.PermissionChecker) runtime.PermissionChecker {
	return permission.DenyOnAsk(runtime.PermissionCheckerFunc(func(ctx context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if spec.Annotations.Destructive {
			return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "destructive tool is forbidden inside sub-agents: " + call.Name}, nil
		}
		return base.Evaluate(ctx, call, spec)
	}))
}

func normalizeSubAgentRules(custom *permission.Rules, roPaths []string) permission.Rules {
	var fc permission.Rules
	if custom == nil {
		fc = permission.SubAgentPreset(roPaths...)
	} else {
		fc = *custom
		fc.Path.AllowRead = append([]string(nil), fc.Path.AllowRead...)
		for _, p := range roPaths {
			if !slices.Contains(fc.Path.AllowRead, p) {
				fc.Path.AllowRead = append(fc.Path.AllowRead, p)
			}
		}
		fc.Sandbox.IsolateWrites = true
		if strings.TrimSpace(fc.Sandbox.Network) == "" {
			fc.Sandbox.Network = "none"
		}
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

type parentWorkspaceCtxKey struct{}

type parentWorkspace struct {
	cwd               string
	extraWritableDirs []string
	readOnlyDirs      []string
}

func parentWorkspaceInterceptor(pw parentWorkspace) runtime.ToolInterceptor {
	cp := parentWorkspace{
		cwd:               pw.cwd,
		extraWritableDirs: append([]string(nil), pw.extraWritableDirs...),
		readOnlyDirs:      append([]string(nil), pw.readOnlyDirs...),
	}
	return func(next runtime.ToolExecFunc) runtime.ToolExecFunc {
		return func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			return next(context.WithValue(ctx, parentWorkspaceCtxKey{}, cp), call)
		}
	}
}

func parentWorkspaceFromContext(ctx context.Context) (parentWorkspace, bool) {
	if ctx == nil {
		return parentWorkspace{}, false
	}
	pw, ok := ctx.Value(parentWorkspaceCtxKey{}).(parentWorkspace)
	if !ok {
		return parentWorkspace{}, false
	}
	if strings.TrimSpace(pw.cwd) == "" && len(pw.extraWritableDirs) == 0 && len(pw.readOnlyDirs) == 0 {
		return parentWorkspace{}, false
	}
	return pw, true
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

	perm := mode.Perm() | 0o600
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
