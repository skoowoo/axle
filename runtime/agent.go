package runtime

import (
	"context"
	"errors"
	"io"
	"maps"
	"sync"
	"time"
)

// --- Run Contracts ---

type RunInput struct {
	SessionID      string
	Blocks         []ContentBlock
	Model          string
	Reasoning      ReasoningEffort
	Reminder       string // optional per-turn ephemeral reminder (<system-reminder>) appended to request tail
	ResponseFormat *ResponseFormat
	NoPersist      bool
	SessionStore   SessionStore // optional per-run store override (when NoPersist is true and nil, a fresh EphemeralStore is used)
	Sink           EventSink    // optional per-run EventSink (serialized alongside Agent-level sinks)
	Approver       Approver     // optional per-run Approver override (e.g. DenyApprover() for unattended turns or SuspendApprover())
	Meta           map[string]any
}

type RunResult struct {
	RunID           string
	SessionID       string
	Message         Message
	Steps           int
	TotalUsage      Usage
	LastInputTokens int
	ContextWindow   int
	StopReason      StopReason
	PendingAction   *PendingAction // non-nil when StopReason == StopSuspended
	Duration        time.Duration
}

// --- Agent Lifecycle ---

// Agent is Axle's stateless, multi-session runtime coordinator: a thin public
// facade over immutable configuration and a few focused collaborators.
//
//   - live:   hot-swappable LLM provider, context window, and permission checker
//   - events: EventSink fan-out serialized per run
//   - models: model streaming with interceptors, retry, and response assembly
//   - gate:   per-session lock table
//   - active: steer queues of in-flight runs
//
// Every Run and ResumeSuspended executes on its own loop holding all mutable per-run state.
type Agent struct {
	agentConfig
	live   agentLive
	events eventBus
	models modelClient
	gate   sessionGate
	active activeRunTable
}

// agentConfig holds fields that are immutable once New completes.
type agentConfig struct {
	model            string
	reasoning        ReasoningEffort
	maxTokens        int
	promptComposer   PromptComposer
	sessionEngine    SessionEngine
	sessions         SessionStore
	sessionMeta      SessionMeta
	toolDispatcher   ToolDispatcher
	loopPolicies     []LoopPolicy
	staticTools      []Tool
	toolSources      []ToolSource
	toolInterceptors []ToolInterceptor
	approver         Approver
	budgets          RunBudgets
	toolTimeout      time.Duration
	runReminders     []Reminder
	stepReminders    []Reminder
}

func New(opts ...Option) (*Agent, error) {
	a := &Agent{
		agentConfig: agentConfig{
			reasoning:   DefaultReasoning,
			toolTimeout: DefaultToolTimeout,
			budgets: RunBudgets{
				MaxToolConcurrency: DefaultMaxToolConcurrency,
			},
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	if a.live.llmProvider == nil {
		return nil, errors.New("axle: provider is required")
	}
	if (len(a.staticTools) > 0 || len(a.toolSources) > 0) && a.toolDispatcher == nil {
		return nil, errors.New("axle: tool dispatcher is required")
	}
	a.fillDefaults()
	return a, nil
}

func (a *Agent) fillDefaults() {
	if a.sessions == nil {
		a.sessions = NewEphemeralStore()
	}
	if a.sessionEngine == nil {
		a.sessionEngine = passthroughSessionEngine{}
	}
	if a.promptComposer == nil {
		a.promptComposer = noopPromptComposer{}
	}
	if a.models.retry == nil {
		a.models.retry = RetryPolicyFunc(DefaultRetryPolicy)
	}
	if a.live.permission == nil {
		a.live.permission = PermissionCheckerFunc(DefaultPermissionChecker)
	}
	if a.approver == nil {
		a.approver = DenyApprover()
	}

	concurrency := a.budgets.MaxToolConcurrency
	if concurrency <= 0 {
		concurrency = DefaultMaxToolConcurrency
	}
	budgets := RunBudgets{MaxToolConcurrency: concurrency}
	for _, p := range a.loopPolicies {
		if br, ok := p.(BudgetReporter); ok {
			br.ReportBudget(&budgets)
		}
	}
	a.budgets = budgets
}

// RunText is a convenience wrapper for running a single text prompt on sessionID.
func (a *Agent) RunText(ctx context.Context, sessionID, text string) (*RunResult, error) {
	return a.Run(ctx, RunInput{
		SessionID: sessionID,
		Blocks:    []ContentBlock{TextBlock(text)},
	})
}

// Close is a terminal shutdown hook that cancels and waits for any in-flight
// background maintenance work (such as post-run async pre-compaction when the
// SessionEngine implements io.Closer). Once closed, future runs will not
// schedule new background pre-compaction tasks. Safe to call multiple times.
func (a *Agent) Close() error {
	if a == nil {
		return nil
	}
	if c, ok := a.sessionEngine.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// WithSessionLock cancels any in-flight background async compaction for sessionID,
// acquires the per-session execution lock, and invokes fn. External subsystems such
// as session.Fork, session.Compact, and session.Delete use this to coordinate safely
// with live runs.
func (a *Agent) WithSessionLock(ctx context.Context, sessionID string, fn func() error) error {
	if fn == nil {
		return nil
	}
	if a == nil {
		return fn()
	}
	release, err := a.enterSession(ctx, sessionID)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

// BuildCompactRequest assembles a live SessionCompactRequest for sessionID using
// this Agent's active prompt, tools, model, retry-wrapped stream, and event sink.
// Callers (such as session.Compact) should invoke it inside WithSessionLock.
func (a *Agent) BuildCompactRequest(ctx context.Context, sessionID, model string, records []Record) (SessionCompactRequest, error) {
	if a == nil {
		return SessionCompactRequest{}, errors.New("axle: agent is required")
	}
	if sessionID == "" {
		return SessionCompactRequest{}, errors.New("axle: session id is required")
	}
	resolvedModel := a.resolveModel(model)
	sameModel := resolvedModel == a.model
	var (
		sysPrompt SystemPrompt
		specs     []ToolSpec
	)
	if sameModel {
		tools, err := a.resolveTools(ctx, 1, sessionID, a.sessions, nil)
		if err != nil {
			return SessionCompactRequest{}, err
		}
		specs = make([]ToolSpec, 0, len(tools))
		for _, t := range tools {
			specs = append(specs, t.Spec())
		}
		sysPrompt, err = a.promptComposer.Compose(ctx, PromptState{
			SessionID: sessionID,
			Tools:     specs,
		})
		if err != nil {
			return SessionCompactRequest{}, err
		}
	}
	req := a.newCompactRequest(ctx, a.sessions, sessionID, 0, resolvedModel, sysPrompt, specs, records, nil)
	req.SameModel = sameModel
	return req, nil
}

// newCompactRequest fills the Agent-owned live fields shared by in-loop
// compaction and Agent.BuildCompactRequest.
func (a *Agent) newCompactRequest(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	model string,
	sysPrompt SystemPrompt,
	tools []ToolSpec,
	records []Record,
	emit func(Event),
) SessionCompactRequest {
	if model == "" {
		model = a.model
	}
	if emit == nil {
		emit = func(ev Event) { a.events.emit(ctx, ev) }
	}
	return SessionCompactRequest{
		Store:         store,
		SessionID:     sessionID,
		Step:          step,
		Model:         model,
		ContextWindow: a.ContextWindow(),
		MaxTokens:     a.maxTokens,
		System:        sysPrompt,
		Tools:         tools,
		Records:       records,
		Stream:        a.models.compactionStream(&a.live, &a.events, sessionID, step),
		Emit:          emit,
		AcquireLock:   a.gate.lock,
	}
}

// --- Accessors & Live Mutators ---

// SessionStore returns the SessionStore bound to this Agent.
func (a *Agent) SessionStore() SessionStore {
	if a == nil {
		return nil
	}
	return a.sessions
}

// SessionEngine returns the SessionEngine bound to this Agent.
func (a *Agent) SessionEngine() SessionEngine {
	if a == nil {
		return nil
	}
	return a.sessionEngine
}

// SessionMeta returns a copy of the default SessionMeta configured on this Agent.
func (a *Agent) SessionMeta() SessionMeta {
	if a == nil {
		return SessionMeta{}
	}
	return a.sessionOpenMeta(a.model, nil)
}

func (a *Agent) ContextWindow() int {
	return a.live.getContextWindow()
}

// SetLLMProvider atomically replaces the Agent's backing LLM provider for future model calls.
func (a *Agent) SetLLMProvider(p LLMProvider) {
	a.live.setLLMProvider(p)
}

func (a *Agent) SetContextWindow(tokens int) {
	a.live.setContextWindow(tokens)
}

func (a *Agent) SetPermissionChecker(policy PermissionChecker) {
	a.live.setPermission(policy)
}

// SetAsyncCompaction enables or disables post-run background pre-compaction
// when the configured SessionEngine implements AsyncCompactor.
func (a *Agent) SetAsyncCompaction(enabled bool) {
	if a == nil {
		return
	}
	if ac := a.asyncCompactor(); ac != nil {
		ac.SetAsync(enabled)
	}
}

// --- Internal Resolution ---

func (a *Agent) resolveModel(override string) string {
	if override != "" && override != "default" {
		return override
	}
	return a.model
}

func (a *Agent) resolveReasoning(base, override ReasoningEffort) ReasoningEffort {
	r := NormalizeReasoningEffort(base)
	if parsed, ok := ParseReasoningEffort(string(override)); ok {
		return parsed
	}
	return r
}

func (a *Agent) effectiveApprover(override Approver) Approver {
	if override != nil {
		return override
	}
	if a == nil {
		return nil
	}
	return a.approver
}

func (a *Agent) sessionOpenMeta(model string, runMeta map[string]any) SessionMeta {
	sm := SessionMeta{
		Cwd:   a.sessionMeta.Cwd,
		Model: model,
	}
	if sm.Model == "" {
		sm.Model = a.sessionMeta.Model
	}
	if len(a.sessionMeta.Meta) > 0 || len(runMeta) > 0 {
		sm.Meta = make(map[string]any, len(a.sessionMeta.Meta)+len(runMeta))
		maps.Copy(sm.Meta, a.sessionMeta.Meta)
		maps.Copy(sm.Meta, runMeta)
	}
	return sm
}

// resolveTools collects tools from registered sources, deduplicating by name so
// later registrations cleanly override earlier ones (e.g. overriding a built-in tool).
func (a *Agent) resolveTools(ctx context.Context, step int, sessionID string, store SessionStore, meta map[string]any) ([]Tool, error) {
	var raw []Tool
	sources := a.toolSources
	if len(a.staticTools) > 0 {
		sources = append([]ToolSource{staticToolSource(a.staticTools)}, a.toolSources...)
	}
	for _, ts := range sources {
		var metaCopy map[string]any
		if len(meta) > 0 {
			metaCopy = make(map[string]any, len(meta))
			maps.Copy(metaCopy, meta)
		}
		state := ToolSourceState{
			Step:      step,
			SessionID: sessionID,
			Store:     store,
			Meta:      metaCopy,
		}
		tools, err := ts.Tools(ctx, state)
		if err != nil {
			return nil, err
		}
		raw = append(raw, tools...)
	}
	inSubAgent := InSubAgent(ctx)
	index := make(map[string]int, len(raw))
	out := make([]Tool, 0, len(raw))
	for _, t := range raw {
		if t == nil {
			continue
		}
		spec := t.Spec()
		if inSubAgent && (spec.Annotations.SubAgent || spec.Annotations.Interactive) {
			continue
		}
		name := spec.Name
		if idx, exists := index[name]; exists {
			out[idx] = t
			continue
		}
		index[name] = len(out)
		out = append(out, t)
	}
	return out, nil
}

// --- Live Configuration ---

// agentLive holds the hot-swappable configuration that may change between runs.
type agentLive struct {
	mu            sync.RWMutex
	llmProvider   LLMProvider
	contextWindow int
	permission    PermissionChecker
}

func (l *agentLive) getLLMProvider() LLMProvider {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.llmProvider
}

func (l *agentLive) setLLMProvider(p LLMProvider) {
	if p == nil {
		return
	}
	l.mu.Lock()
	l.llmProvider = p
	l.mu.Unlock()
}

func (l *agentLive) getContextWindow() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.contextWindow
}

func (l *agentLive) setContextWindow(tokens int) {
	if tokens < 0 {
		tokens = 0
	}
	l.mu.Lock()
	l.contextWindow = tokens
	l.mu.Unlock()
}

func (l *agentLive) getPermission() PermissionChecker {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.permission
}

func (l *agentLive) setPermission(policy PermissionChecker) {
	if policy == nil {
		return
	}
	l.mu.Lock()
	l.permission = policy
	l.mu.Unlock()
}
