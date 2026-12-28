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
	DefaultDoomLoopLimit      = 3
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
	StopReason      string
	PendingAction   *PendingAction // non-nil when StopReason == "suspended"
	Duration        time.Duration
}

type sessionLock struct {
	ch   chan struct{}
	refs int
}

type Agent struct {
	mu                 sync.RWMutex
	sessionLocksMu     sync.Mutex
	sessionLocks       map[string]*sessionLock
	activeMu           sync.Mutex
	activeRuns         map[string]*steerQueue
	provider           Provider
	model              string
	contextWindow      int
	reasoning          ReasoningEffort
	maxTokens          int
	cwd                string
	extraWritableDirs  []string
	instructions       string
	retry              RetryPolicy
	modelInterceptors  []ModelInterceptor
	promptComposer     PromptComposer
	projectContext     ProjectContextSource
	historyView        HistoryView
	tokenEstimator     TokenEstimator
	compactTrigger     CompactTrigger
	compactor          Compactor
	staticTools        []Tool
	toolSources        []ToolSource
	toolInterceptors   []ToolInterceptor
	truncator          OutputTruncator
	permission         PermissionPolicy
	approver           Approver
	stopCondition      StopCondition
	stopConditions     []StopCondition
	maxSteps           int
	maxTotalTokens     int
	toolTimeout        time.Duration
	maxToolConcurrency int
	doomLoopLimit      int
	sessions           SessionStore
	skillSources       []SkillSource
	sinks              []EventSink
	runReminders       []RunReminder
	stepReminders      []StepReminder
}

func New(opts ...Option) (*Agent, error) {
	e := &Agent{
		sessionLocks:       map[string]*sessionLock{},
		contextWindow:      200_000,
		reasoning:          DefaultReasoning,
		maxTokens:          8192,
		maxSteps:           DefaultMaxSteps,
		toolTimeout:        DefaultToolTimeout,
		maxToolConcurrency: DefaultMaxToolConcurrency,
		doomLoopLimit:      DefaultDoomLoopLimit,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if e.provider == nil {
		return nil, errors.New("axle: provider is required")
	}
	e.fillDefaults()
	return e, nil
}

func (e *Agent) ContextWindow() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.contextWindow
}

// SetProvider atomically replaces the Agent's backing model Provider for future model calls.
func (e *Agent) SetProvider(p Provider) {
	if p == nil {
		return
	}
	e.mu.Lock()
	e.provider = p
	e.mu.Unlock()
}

func (e *Agent) SetContextWindow(tokens int) {
	if tokens > 0 {
		e.mu.Lock()
		e.contextWindow = tokens
		e.mu.Unlock()
	}
}

func (e *Agent) SetPermissionPolicy(policy PermissionPolicy) {
	if policy == nil {
		return
	}
	e.mu.Lock()
	e.permission = policy
	e.mu.Unlock()
}

func (e *Agent) LoadSession(ctx context.Context, sessionID string) ([]Record, error) {
	return e.sessions.Load(ctx, sessionID)
}

// Fork branches a new independent linear session from sourceSessionID at atRecordID
// (or the latest record when atRecordID is empty).
func (e *Agent) Fork(ctx context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error) {
	if strings.TrimSpace(sourceSessionID) == "" {
		return "", errors.New("axle: source session id is required")
	}
	unlock, err := e.lockSession(ctx, sourceSessionID)
	if err != nil {
		return "", err
	}
	defer unlock()

	if forker, ok := e.sessions.(SessionForker); ok {
		return forker.Fork(ctx, sourceSessionID, atRecordID, newSessionID)
	}

	srcRecs, err := e.sessions.Load(ctx, sourceSessionID)
	if err != nil {
		return "", err
	}
	if len(srcRecs) == 0 {
		return "", fmt.Errorf("axle: session %q not found", sourceSessionID)
	}
	if target := strings.TrimSpace(newSessionID); target != "" {
		if existing, lerr := e.sessions.Load(ctx, target); lerr == nil && len(existing) > 0 {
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

	newID, err := e.sessions.OpenOrCreate(ctx, newSessionID, SessionMeta{Cwd: e.cwd, Model: e.model})
	if err != nil {
		return "", err
	}
	newRecs, _ := e.sessions.Load(ctx, newID)
	newRecs, err = appendRecord(ctx, e.sessions, newID, newRecs, Record{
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
		newRecs, err = appendRecord(ctx, e.sessions, newID, newRecs, cp)
		if err != nil {
			return "", err
		}
	}
	return newID, nil
}

func (e *Agent) fillDefaults() {
	if e.promptComposer == nil {
		e.promptComposer = PromptComposerFunc(DefaultPromptComposer)
	}
	if e.historyView == nil {
		e.historyView = HistoryViewFunc(DefaultHistoryView)
	}
	if e.tokenEstimator == nil {
		e.tokenEstimator = TokenEstimatorFunc(DefaultTokenEstimator)
	}
	if e.truncator == nil {
		e.truncator = OutputTruncatorFunc(DefaultOutputTruncator)
	}
	if e.retry == nil {
		e.retry = RetryPolicyFunc(DefaultRetryPolicy)
	}
	if e.permission == nil {
		e.permission = PermissionPolicyFunc(DefaultPermissionPolicy)
	}
	if e.approver == nil {
		e.approver = ApproverFunc(func(_ context.Context, _ ToolCall, _ string) (bool, error) {
			return false, nil
		})
	}
	var conds []StopCondition
	if e.maxSteps > 0 {
		conds = append(conds, MaxSteps(e.maxSteps))
	}
	if e.maxTotalTokens > 0 {
		conds = append(conds, MaxTotalTokens(e.maxTotalTokens))
	}
	conds = append(conds, e.stopConditions...)
	if len(conds) == 0 {
		e.stopCondition = StopConditionFunc(func(context.Context, StopState) (bool, string) { return false, "" })
	} else {
		e.stopCondition = ComposeStopConditions(conds...)
	}
	if e.sessions == nil {
		e.sessions = NewMemorySessionStore()
	}
}

func (e *Agent) lockSession(ctx context.Context, sessionID string) (func(), error) {
	if sessionID == "" {
		return func() {}, nil
	}
	e.sessionLocksMu.Lock()
	lk := e.sessionLocks[sessionID]
	if lk == nil {
		lk = &sessionLock{ch: make(chan struct{}, 1)}
		e.sessionLocks[sessionID] = lk
	}
	lk.refs++
	e.sessionLocksMu.Unlock()

	releaseRef := func() {
		e.sessionLocksMu.Lock()
		lk.refs--
		if lk.refs == 0 && e.sessionLocks[sessionID] == lk {
			delete(e.sessionLocks, sessionID)
		}
		e.sessionLocksMu.Unlock()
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

// resolveTools collects static and dynamic tools, deduplicating by name so later
// registrations cleanly override earlier ones (e.g. overriding a built-in tool).
func (e *Agent) resolveTools(ctx context.Context, step int, sessionID string, hasSkills, hasCompacted bool, meta map[string]any) ([]Tool, error) {
	stepMeta := make(map[string]any, len(meta)+3)
	maps.Copy(stepMeta, meta)
	stepMeta[MetaKeySessionID] = sessionID
	stepMeta[MetaKeyHasSkills] = hasSkills
	stepMeta[MetaKeyHasCompactedHistory] = hasCompacted

	var raw []Tool
	raw = append(raw, e.staticTools...)
	for _, ts := range e.toolSources {
		tools, err := ts.Tools(ctx, step, stepMeta)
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
		if inSubAgent && (IsSubAgentTool(spec) || IsInteractiveTool(spec)) {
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
func (e *Agent) Skills(ctx context.Context) []SkillMeta {
	return e.collectSkills(ctx)
}

// SkillResources returns relative companion resource paths for the named skill, if available.
func (e *Agent) SkillResources(ctx context.Context, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	for _, src := range e.skillSources {
		rl, ok := src.(SkillResourceLister)
		if !ok {
			continue
		}
		res, err := rl.ListSkillResources(ctx, name)
		if err == nil {
			return res
		}
		if errors.Is(err, ErrSkillNotFound) {
			continue
		}
		return nil
	}
	return nil
}

func (e *Agent) collectSkills(ctx context.Context) []SkillMeta {
	seen := map[string]struct{}{}
	var out []SkillMeta
	for _, src := range e.skillSources {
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

// RunApproverFromContext returns the per-run Approver override attached via RunInput or ResumeInput.
func RunApproverFromContext(ctx context.Context) (Approver, bool) {
	st := runContextFrom(ctx)
	if st == nil || st.approver == nil {
		return nil, false
	}
	return st.approver, true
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

func (e *Agent) emit(ctx context.Context, ev Event) {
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
	for _, s := range e.sinks {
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
