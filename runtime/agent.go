package runtime

import (
	"context"
	"errors"
	"sync"
	"time"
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
	Instructions   string // optional per-turn ephemeral instructions (<system-reminder>)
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
	Suspended       *PendingAction // non-nil when StopReason == "suspended"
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
	extraDirs          []string
	permissionMode     string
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
	toolProviders      []ToolProvider
	toolInterceptors   []ToolInterceptor
	truncator          OutputTruncator
	permission         PermissionPolicy
	approver           Approver
	stopCondition      StopCondition
	stopConditions     []StopCondition
	maxSteps           int
	toolTimeout        time.Duration
	toolTimeoutSet     bool
	maxToolConcurrency int
	doomLoopLimit      int
	doomLoopSet        bool
	sessions           SessionStore
	skillSources       []SkillSource
	sinks              []EventSink
	contextProviders   []ContextProvider
}

func New(opts ...Option) (*Agent, error) {
	e := &Agent{
		sessionLocks:       map[string]*sessionLock{},
		contextWindow:      200_000,
		reasoning:          ReasoningDefault,
		maxTokens:          8192,
		instructions:       DefaultBaseInstructions,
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

func (e *Agent) LoadSession(ctx context.Context, sessionID string) ([]Record, error) {
	return e.sessions.Load(ctx, sessionID)
}

func (e *Agent) fillDefaults() {
	if e.promptComposer == nil {
		e.promptComposer = PromptComposerFunc(DefaultPromptComposer)
	}
	if !e.projectContextSet {
		e.projectContext = ProjectContextFunc(DefaultProjectContext)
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
func (e *Agent) resolveTools(ctx context.Context, step int, meta map[string]any) ([]Tool, error) {
	var raw []Tool
	if readerTool := e.buildSkillTool(); readerTool != nil {
		raw = append(raw, readerTool)
	}
	raw = append(raw, e.staticTools...)
	for _, tp := range e.toolProviders {
		ts, err := tp.Tools(ctx, step, meta)
		if err != nil {
			return nil, err
		}
		raw = append(raw, ts...)
	}
	index := make(map[string]int, len(raw))
	out := make([]Tool, 0, len(raw))
	for _, t := range raw {
		if t == nil {
			continue
		}
		name := t.Spec().Name
		if idx, exists := index[name]; exists {
			out[idx] = t
			continue
		}
		index[name] = len(out)
		out = append(out, t)
	}
	return out, nil
}

func (e *Agent) buildSkillTool() Tool {
	var readers []SkillReader
	for _, src := range e.skillSources {
		if r, ok := src.(SkillReader); ok {
			readers = append(readers, r)
		}
	}
	if len(readers) == 0 {
		return nil
	}
	type loadSkillIn struct {
		Name string `json:"name" jsonschema:"Name of the skill to load"`
		Path string `json:"path,omitempty" jsonschema:"Optional relative path inside the skill directory (defaults to SKILL.md)"`
	}
	return NewFuncTool("load_skill", "Load a skill's SKILL.md instructions or one of its companion resource files by name.", func(ctx context.Context, in loadSkillIn) (string, error) {
		var lastErr error
		for _, r := range readers {
			content, err := r.ReadSkill(ctx, in.Name, in.Path)
			if err == nil {
				return content, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return "", lastErr
		}
		return "", errors.New("skill not found: " + in.Name)
	}, FuncToolReadOnly())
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

func (e *Agent) emit(ev Event) {
	e.emitMu.Lock()
	defer e.emitMu.Unlock()
	for _, s := range e.sinks {
		if s != nil {
			s.Emit(ev)
		}
	}
}
