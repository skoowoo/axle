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
	Meta           map[string]any
}

type RunResult struct {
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
	emitMu             sync.Mutex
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
	permissionModeHint string
	instructions       string
	retry              RetryPolicy
	modelInterceptors  []ModelInterceptor
	promptComposer     PromptComposer
	projectContext     ProjectContextSource
	projectContextSet  bool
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
	toolTimeoutSet     bool
	maxToolConcurrency int
	doomLoopLimit      int
	doomLoopSet        bool
	sessions           SessionStore
	skillSources       []SkillSource
	sinks              []EventSink
	contextSources     []ContextSource
}

func New(opts ...Option) (*Agent, error) {
	e := &Agent{
		sessionLocks:       map[string]*sessionLock{},
		contextWindow:      200_000,
		reasoning:          ReasoningDefault,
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

func (e *Agent) SetPermissionModeHint(mode string) {
	e.mu.Lock()
	e.permissionModeHint = mode
	e.mu.Unlock()
}

func (e *Agent) permissionModeHintValue() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.permissionModeHint
}

func (e *Agent) LoadSession(ctx context.Context, sessionID string) ([]Record, error) {
	return e.sessions.Load(ctx, sessionID)
}

// Rewind appends an immutable RecordRewind rolling the session's active timeline
// back to targetRecordID (empty string rewinds to before the first message).
func (e *Agent) Rewind(ctx context.Context, sessionID, targetRecordID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("axle: session id is required")
	}
	unlock, err := e.lockSession(ctx, sessionID)
	if err != nil {
		return err
	}
	defer unlock()

	records, err := e.sessions.Load(ctx, sessionID)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return fmt.Errorf("axle: session %q not found", sessionID)
	}
	target := strings.TrimSpace(targetRecordID)
	if target != "" {
		eff := EffectiveRecords(records)
		idx, rerr := ResolveRecordID(eff, target)
		if rerr != nil {
			return fmt.Errorf("axle: session %q: %w", sessionID, rerr)
		}
		target = eff[idx].ID
	}
	_, err = appendRecord(ctx, e.sessions, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordRewind,
		RewindTo:  target,
		CreatedAt: time.Now(),
	})
	return err
}

// Fork branches a new independent linear session from sourceSessionID at atRecordID
// (or the latest effective record when atRecordID is empty).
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
	eff := EffectiveRecords(srcRecs)
	cut := len(eff)
	actualAt := ""
	if strings.TrimSpace(atRecordID) != "" {
		idx, rerr := ResolveRecordID(eff, atRecordID)
		if rerr != nil {
			return "", fmt.Errorf("axle: session %q: %w", sourceSessionID, rerr)
		}
		cut = idx + 1
		actualAt = eff[idx].ID
	} else if len(eff) > 0 {
		actualAt = eff[len(eff)-1].ID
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
	for _, r := range eff[:cut] {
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
	conds = append(conds, e.stopConditions...)
	if len(conds) == 0 {
		e.stopCondition = StopConditionFunc(func(context.Context, StopState) (bool, string) { return false, "" })
	} else {
		e.stopCondition = ComposeStopConditions(conds...)
	}
	if e.sessions == nil {
		e.sessions = newMemorySessionStore()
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

func (e *Agent) emit(ctx context.Context, ev Event) {
	e.emitMu.Lock()
	for _, s := range e.sinks {
		if s != nil {
			s.Emit(ev)
		}
	}
	e.emitMu.Unlock()

	if scope := subAgentScopeFromContext(ctx); scope != nil && scope.forwardEvent != nil {
		scope.forwardEvent(ev)
	}
}
