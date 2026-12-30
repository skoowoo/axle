package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	DefaultMaxSteps           = 64
	DefaultToolTimeout        = 5 * time.Minute
	DefaultMaxToolConcurrency = 8
	DefaultRepeatFailLimit    = 3
)

type RunInput struct {
	SessionID      string
	Blocks         []ContentBlock
	Model          string
	Reasoning      ReasoningEffort
	Reminder       string // optional per-turn ephemeral reminder (<system-reminder>) appended to request tail
	ResponseFormat *ResponseFormat
	NoPersist      bool
	Sink           EventSink // optional per-run EventSink (serialized alongside Agent-level sinks)
	Approver       Approver  // optional per-run Approver override (e.g. DenyApprover() for unattended turns or SuspendApprover())
	Meta           map[string]any
}

// RunInfo exposes immutable per-invocation metadata to tools, interceptors,
// approvers, and context sources via RunInfoFromContext.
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

type agentLive struct {
	mu              sync.RWMutex
	llmProvider     LLMProvider
	contextWindow   int
	permission      PermissionChecker
	asyncCompaction bool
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

func (l *agentLive) getAsyncCompaction() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.asyncCompaction
}

func (l *agentLive) setAsyncCompaction(enabled bool) {
	l.mu.Lock()
	l.asyncCompaction = enabled
	l.mu.Unlock()
}

// agentConfig holds fields that are immutable once New completes.
type agentConfig struct {
	model             string
	reasoning         ReasoningEffort
	maxTokens         int
	cwd               string
	extraWritableDirs []string
	readOnlyDirs      []string
	instructions      string
	retry             RetryPolicy
	modelInterceptors []ModelInterceptor
	promptComposer    PromptComposer
	projectContext    ProjectContextSource
	historyView       HistoryView
	tokenEstimator    TokenEstimator
	compactTrigger    CompactTrigger
	compactor         Compactor
	staticTools       []Tool
	toolSources       []ToolSource
	toolInterceptors  []ToolInterceptor
	truncator         OutputTruncator
	approver          Approver
	stopCondition     StopCondition
	stopOwned         bool
	budgets           runBudgets
	toolTimeout       time.Duration
	sessions          SessionStore
	skillSources      []SkillSource
	sinks             []EventSink
	runReminders      []RunReminder
	stepReminders     []StepReminder
}

type Agent struct {
	agentConfig
	live         agentLive
	locks        sessionLockTable
	active       activeRunTable
	asyncCompact asyncCompactManager
}

func New(opts ...Option) (*Agent, error) {
	a := &Agent{
		agentConfig: agentConfig{
			reasoning:   DefaultReasoning,
			toolTimeout: DefaultToolTimeout,
			budgets: runBudgets{
				maxSteps:           DefaultMaxSteps,
				repeatFailLimit:    DefaultRepeatFailLimit,
				maxToolConcurrency: DefaultMaxToolConcurrency,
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
	a.fillDefaults()
	return a, nil
}

func (a *Agent) ContextWindow() int {
	return a.live.getContextWindow()
}

// Close is a terminal shutdown hook that cancels and waits for any in-flight
// background maintenance work (such as post-run async pre-compaction). Once
// closed, future runs will not schedule new background pre-compaction tasks.
// Safe to call multiple times.
func (a *Agent) Close() error {
	a.asyncCompact.close()
	return nil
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

// SetAsyncCompaction enables or disables post-run background pre-compaction.
func (a *Agent) SetAsyncCompaction(enabled bool) {
	if a == nil {
		return
	}
	a.live.setAsyncCompaction(enabled)
}

func (a *Agent) loadSessionHistory(ctx context.Context, sessionID string) ([]Record, error) {
	if hr, ok := a.sessions.(SessionHistoryReader); ok {
		return hr.LoadHistory(ctx, sessionID)
	}
	return a.sessions.Load(ctx, sessionID)
}

// History returns the complete chronological record timeline for sessionID
// across all retained archives and the active log.
func (a *Agent) History(ctx context.Context, sessionID string) ([]Record, error) {
	return a.loadSessionHistory(ctx, sessionID)
}

// HasSession reports whether sessionID has any persisted records in the active
// log without reading rotated archive files.
func (a *Agent) HasSession(ctx context.Context, sessionID string) (bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return false, nil
	}
	recs, err := a.sessions.Load(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return len(recs) > 0, nil
}

// Fork branches a new independent linear session from sourceSessionID at atRecordID
// (or the latest record when atRecordID is empty).
func (a *Agent) Fork(ctx context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error) {
	if strings.TrimSpace(sourceSessionID) == "" {
		return "", errors.New("axle: source session id is required")
	}
	a.asyncCompact.cancel(sourceSessionID)
	unlock, err := a.locks.acquire(ctx, sourceSessionID)
	if err != nil {
		return "", err
	}
	defer unlock()

	if forker, ok := a.sessions.(SessionForker); ok {
		return forker.Fork(ctx, sourceSessionID, atRecordID, newSessionID)
	}

	srcRecs, err := a.loadSessionHistory(ctx, sourceSessionID)
	if err != nil {
		return "", err
	}
	if len(srcRecs) == 0 {
		return "", fmt.Errorf("axle: session %q not found", sourceSessionID)
	}
	if target := strings.TrimSpace(newSessionID); target != "" {
		if existing, lerr := a.sessions.Load(ctx, target); lerr == nil && len(existing) > 0 {
			return "", fmt.Errorf("axle: target session %q already exists", target)
		}
	}
	cut := len(srcRecs)
	actualAt := ""
	if strings.TrimSpace(atRecordID) != "" {
		idx, rerr := ResolveRecordID(srcRecs, atRecordID)
		if rerr != nil {
			return "", fmt.Errorf("axle: session %q: %w", sourceSessionID, rerr)
		}
		cut = idx + 1
		actualAt = srcRecs[idx].ID
	} else if len(srcRecs) > 0 {
		actualAt = srcRecs[len(srcRecs)-1].ID
	}

	newID, err := a.sessions.OpenOrCreate(ctx, newSessionID, SessionMeta{Cwd: a.cwd, Model: a.model})
	if err != nil {
		return "", err
	}
	newRecs, _ := a.sessions.Load(ctx, newID)
	newRecs, err = appendRecord(ctx, a.sessions, newID, newRecs, Record{
		ID:         uuid.NewString(),
		Kind:       RecordMeta,
		ForkedFrom: &ForkOrigin{SessionID: sourceSessionID, RecordID: actualAt},
		CreatedAt:  time.Now(),
	})
	if err != nil {
		return "", err
	}
	for _, r := range srcRecs[:cut] {
		if r.Kind == RecordMeta || r.Kind == RecordSuspend || r.Kind == RecordResume {
			continue
		}
		cp := r
		cp.Seq = 0
		newRecs, err = appendRecord(ctx, a.sessions, newID, newRecs, cp)
		if err != nil {
			return "", err
		}
	}
	return newID, nil
}

func (a *Agent) fillDefaults() {
	if a.promptComposer == nil {
		a.promptComposer = PromptComposerFunc(MinimalPromptComposer)
	}
	if a.historyView == nil {
		a.historyView = HistoryViewFunc(DefaultHistoryView)
	}
	if a.tokenEstimator == nil {
		a.tokenEstimator = TokenEstimatorFunc(DefaultTokenEstimator)
	}
	if a.truncator == nil {
		a.truncator = OutputTruncatorFunc(DefaultOutputTruncator)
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
	var conds []StopCondition
	if !a.stopOwned {
		if a.budgets.maxSteps > 0 {
			conds = append(conds, MaxSteps(a.budgets.maxSteps))
		}
		if a.budgets.maxTotalTokens > 0 {
			conds = append(conds, MaxTotalTokens(a.budgets.maxTotalTokens))
		}
		if a.budgets.repeatFailLimit > 0 {
			conds = append(conds, RepeatFailLimit(a.budgets.repeatFailLimit))
		}
		if a.stopCondition != nil {
			conds = append(conds, a.stopCondition)
		}
	} else if a.stopCondition != nil {
		conds = append(conds, a.stopCondition)
	}
	if len(conds) == 0 {
		a.stopCondition = StopConditionFunc(func(context.Context, StopState) (bool, StopReason) { return false, "" })
	} else {
		a.stopCondition = ComposeStopConditions(conds...)
	}
	concurrency := a.budgets.maxToolConcurrency
	if concurrency <= 0 {
		concurrency = DefaultMaxToolConcurrency
	}
	a.budgets = runBudgets{
		maxSteps:           StepBudget([]StopCondition{a.stopCondition}),
		maxTotalTokens:     tokenBudget([]StopCondition{a.stopCondition}),
		maxDuration:        durationBudget([]StopCondition{a.stopCondition}),
		repeatFailLimit:    repeatFailBudget([]StopCondition{a.stopCondition}),
		maxToolConcurrency: concurrency,
	}
	if a.sessions == nil {
		a.sessions = NewEphemeralSessionStore()
	}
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

// Skills returns the deduplicated list of Agent Skills currently visible to this Agent.
func (a *Agent) Skills(ctx context.Context) []SkillMeta {
	seen := map[string]struct{}{}
	var out []SkillMeta
	for _, src := range a.skillSources {
		list, err := src.List(ctx)
		if err != nil {
			continue
		}
		for _, sk := range list {
			if _, dup := seen[sk.Name]; dup {
				continue
			}
			seen[sk.Name] = struct{}{}
			out = append(out, sk)
		}
	}
	return out
}

type runCtxKey struct{}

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

// RunInfoFromContext returns the active RunInfo (RunID, SessionID, Meta) for tools,
// interceptors, approvers, and context sources invoked during Agent.Run or Agent.Resume.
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

func (a *Agent) effectiveApprover(override Approver) Approver {
	if override != nil {
		return override
	}
	if a == nil {
		return nil
	}
	return a.approver
}

type denyApprover struct{}

func (denyApprover) Approve(_ context.Context, _ ToolCall, _ string) (bool, error) {
	return false, nil
}

// DenyApprover returns a fail-closed Approver that rejects every Ask decision without
// prompting or suspending. Pass it in RunInput.Approver to run unattended turns on a
// shared interactive Agent/Harness.
func DenyApprover() Approver { return denyApprover{} }

type approvedToolCallKey struct{}

func withApprovedCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvedToolCallKey{}, true)
}

// IsApprovedCall reports whether the current tool invocation was already explicitly
// approved via Agent.Resume (used by delegated executors such as agsh to avoid re-prompting).
func IsApprovedCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(approvedToolCallKey{}).(bool)
	return v
}

func (a *Agent) emit(ctx context.Context, ev Event) {
	rc := runContextFrom(ctx)
	if ev.RunID == "" && rc != nil {
		ev.RunID = rc.runID
	}
	if len(ev.Meta) > 0 {
		cp := make(map[string]any, len(ev.Meta))
		maps.Copy(cp, ev.Meta)
		ev.Meta = cp
	}

	if rc != nil {
		// Serialize events within the same Run (e.g. concurrent read-only tools)
		// without blocking other concurrent sessions on the same Agent.
		rc.emitMu.Lock()
	}
	for _, s := range a.sinks {
		if s != nil {
			s.Emit(ev)
		}
	}
	if rc != nil && rc.sink != nil {
		rc.sink.Emit(ev)
	}
	if rc != nil {
		rc.emitMu.Unlock()
	}

	if scope := subAgentScopeFromContext(ctx); scope != nil && scope.forwardEvent != nil {
		scope.forwardEvent(ev)
	}
}
