package agent

import (
	"context"
	"errors"
	"sync"
	"time"
)

const DefaultMaxSteps = 64

type RunInput struct {
	SessionID        string
	Blocks           []ContentBlock
	Model            string
	Reasoning        ReasoningEffort
	HostInstructions string
	ReplaceBase      *bool
	NoPersist        bool
	Meta             map[string]any
}

type RunResult struct {
	SessionID       string
	Message         Message
	Steps           int
	TotalUsage      Usage
	LastInputTokens int
	ContextWindow   int
	StopReason      string
	Duration        time.Duration
}

type Agent struct {
	mu                sync.RWMutex
	emitMu            sync.Mutex
	provider          Provider
	model             string
	contextWindow     int
	reasoning         ReasoningEffort
	maxTokens         int
	cwd               string
	extraDirs         []string
	baseInstructions  string
	hostInstructions  string
	replaceBase       bool
	retry             RetryPolicy
	modelInterceptors []ModelInterceptor
	promptComposer    PromptComposer
	projectContext    ProjectContextSource
	projectContextSet bool
	historyView       HistoryView
	tokenEstimator    TokenEstimator
	compactTrigger    CompactTrigger
	compactor         Compactor
	staticTools       []Tool
	toolProviders     []ToolProvider
	toolInterceptors  []ToolInterceptor
	truncator         OutputTruncator
	permission        PermissionPolicy
	approver          Approver
	stopCondition     StopCondition
	sessions          SessionStore
	skillSources      []SkillSource
	sinks             []EventSink
}

func New(opts ...Option) (*Agent, error) {
	e := &Agent{
		contextWindow:    200_000,
		reasoning:        ReasoningDefault,
		maxTokens:        8192,
		baseInstructions: DefaultBaseInstructions,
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
	if e.stopCondition == nil {
		e.stopCondition = StopConditionFunc(func(_ context.Context, s StopState) (bool, string) {
			if s.Step >= DefaultMaxSteps {
				return true, "max_steps"
			}
			return false, ""
		})
	}
	if e.sessions == nil {
		e.sessions = newMemorySessionStore()
	}
}

// resolveTools collects static and dynamic tools, deduplicating by name so later
// registrations cleanly override earlier ones (e.g. overriding a built-in tool).
func (e *Agent) resolveTools(ctx context.Context, step int, meta map[string]any) ([]Tool, error) {
	raw := append([]Tool(nil), e.staticTools...)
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

func (e *Agent) collectSkills(ctx context.Context) []SkillMeta {
	var out []SkillMeta
	for _, src := range e.skillSources {
		if list, err := src.List(ctx); err == nil {
			out = append(out, list...)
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
