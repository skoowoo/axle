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
	SessionStore   SessionStore // required when NoPersist is true; otherwise optional per-run store override
	Sink           EventSink    // optional per-run EventSink (serialized alongside Agent-level sinks)
	Approver       Approver     // optional per-run Approver override (e.g. DenyApprover() for unattended turns or SuspendApprover())
	Meta           map[string]any
}

// RunInfo exposes immutable per-invocation metadata to tools, interceptors,
// approvers, prompt composers, and reminders via RunInfoFromContext.
type RunInfo struct {
	RunID     string
	SessionID string
	Meta      map[string]any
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

// Agent is Axle's stateless, multi-session runtime coordinator.
type Agent struct {
	agentConfig
	live   agentLive
	locks  sessionLockTable
	active activeRunTable
}

// agentConfig holds fields that are immutable once New completes.
type agentConfig struct {
	model             string
	reasoning         ReasoningEffort
	maxTokens         int
	retry             RetryPolicy
	modelInterceptors []ModelInterceptor
	promptComposer    PromptComposer
	sessionEngine     SessionEngine
	sessions          SessionStore
	sessionMeta       SessionMeta
	toolDispatcher    ToolDispatcher
	loopPolicies      []LoopPolicy
	staticTools       []Tool
	toolSources       []ToolSource
	toolInterceptors  []ToolInterceptor
	approver          Approver
	budgets           RunBudgets
	toolTimeout       time.Duration
	sinks             []EventSink
	runReminders      []Reminder
	stepReminders     []Reminder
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
	if a.sessionEngine == nil {
		return nil, errors.New("axle: session engine is required")
	}
	if a.sessions == nil {
		return nil, errors.New("axle: session store is required")
	}
	if (len(a.staticTools) > 0 || len(a.toolSources) > 0) && a.toolDispatcher == nil {
		return nil, errors.New("axle: tool dispatcher is required")
	}
	a.fillDefaults()
	return a, nil
}

func (a *Agent) fillDefaults() {
	if a.promptComposer == nil {
		a.promptComposer = noopPromptComposer{}
	}
	if a.retry == nil {
		a.retry = RetryPolicyFunc(DefaultRetryPolicy)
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
// as session.Fork and session.Compact use this to coordinate safely with live runs.
func (a *Agent) WithSessionLock(ctx context.Context, sessionID string, fn func() error) error {
	if fn == nil {
		return nil
	}
	if a == nil {
		return fn()
	}
	a.cancelAsyncCompact(sessionID)
	unlock, err := a.locks.acquire(ctx, sessionID)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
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
	if ac, ok := a.sessionEngine.(AsyncCompactor); ok {
		ac.SetAsync(enabled)
	}
}

// --- Run & Approval Context ---

// RunInfoFromContext returns the active RunInfo (RunID, SessionID, Meta) for tools,
// interceptors, approvers, prompt composers, and reminders invoked during Agent.Run
// or Agent.ResumeSuspended.
func RunInfoFromContext(ctx context.Context) (RunInfo, bool) {
	st := runContextFrom(ctx)
	if st == nil {
		return RunInfo{}, false
	}
	var metaCopy map[string]any
	if len(st.meta) > 0 {
		metaCopy = make(map[string]any, len(st.meta))
		maps.Copy(metaCopy, st.meta)
	}
	return RunInfo{
		RunID:     st.runID,
		SessionID: st.sessionID,
		Meta:      metaCopy,
	}, true
}

// RunApproverFromContext returns the effective Approver for the active run:
// RunInput/ResumeInput override when set, otherwise the Agent default.
func RunApproverFromContext(ctx context.Context) (Approver, bool) {
	st := runContextFrom(ctx)
	if st == nil || st.approver == nil {
		return nil, false
	}
	return st.approver, true
}

// WithApprovedCall marks ctx as having already received explicit approval for
// the current tool call so delegated executors such as agsh do not re-prompt.
func WithApprovedCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvedToolCallKey{}, true)
}

// IsApprovedCall reports whether the current tool invocation was already explicitly
// approved via Agent.ResumeSuspended (used by delegated executors such as agsh to avoid re-prompting).
func IsApprovedCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(approvedToolCallKey{}).(bool)
	return v
}

type runCtxKey struct{}
type approvedToolCallKey struct{}

type runContextState struct {
	runID     string
	sessionID string
	meta      map[string]any
	sink      EventSink
	approver  Approver
	emitMu    sync.Mutex
}

func withRunContext(ctx context.Context, runID, sessionID string, sink EventSink, approver Approver, meta map[string]any) (context.Context, *runContextState) {
	if ctx == nil {
		ctx = context.Background()
	}
	var cp map[string]any
	if len(meta) > 0 {
		cp = make(map[string]any, len(meta))
		maps.Copy(cp, meta)
	}
	st := &runContextState{
		runID:     runID,
		sessionID: sessionID,
		meta:      cp,
		sink:      sink,
		approver:  approver,
	}
	return context.WithValue(ctx, runCtxKey{}, st), st
}

func runContextFrom(ctx context.Context) *runContextState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(runCtxKey{}).(*runContextState)
	return st
}

func runIDFromContext(ctx context.Context) string {
	if st := runContextFrom(ctx); st != nil {
		return st.runID
	}
	return ""
}

// --- Internal Resolution & Synchronization ---

func (a *Agent) cancelAsyncCompact(sessionID string) {
	if a == nil || sessionID == "" {
		return
	}
	if ac, ok := a.sessionEngine.(AsyncCompactor); ok {
		ac.CancelAsync(sessionID)
	}
}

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

type sessionLock struct {
	ch   chan struct{}
	refs int
}

type sessionLockTable struct {
	mu    sync.Mutex
	locks map[string]*sessionLock
}

func (t *sessionLockTable) acquire(ctx context.Context, sessionID string) (func(), error) {
	if sessionID == "" {
		return func() {}, nil
	}
	t.mu.Lock()
	if t.locks == nil {
		t.locks = map[string]*sessionLock{}
	}
	lk := t.locks[sessionID]
	if lk == nil {
		lk = &sessionLock{ch: make(chan struct{}, 1)}
		t.locks[sessionID] = lk
	}
	lk.refs++
	t.mu.Unlock()

	releaseRef := func() {
		t.mu.Lock()
		lk.refs--
		if lk.refs == 0 && t.locks[sessionID] == lk {
			delete(t.locks, sessionID)
		}
		t.mu.Unlock()
	}

	select {
	case lk.ch <- struct{}{}:
		return func() {
			<-lk.ch
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}
