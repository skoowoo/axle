package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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
	skillTool          Tool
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
		found := false
		for _, r := range eff {
			if r.ID == target {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("axle: record %q not found in session %q", target, sessionID)
		}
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
		found := -1
		for i, r := range eff {
			if r.ID == atRecordID {
				found = i
				break
			}
		}
		if found < 0 {
			return "", fmt.Errorf("axle: record %q not found in session %q", atRecordID, sourceSessionID)
		}
		cut = found + 1
		actualAt = eff[found].ID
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
	e.skillTool = e.buildSkillTool()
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
// Built-in load_skill and recall_history tools are only exposed when relevant.
func (e *Agent) resolveTools(ctx context.Context, step int, meta map[string]any, hasSkills bool, recallTool Tool) ([]Tool, error) {
	var raw []Tool
	if hasSkills && e.skillTool != nil {
		raw = append(raw, e.skillTool)
	}
	if recallTool != nil {
		raw = append(raw, recallTool)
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
	type readerEntry struct {
		source SkillSource
		reader SkillReader
	}
	var entries []readerEntry
	for _, src := range e.skillSources {
		if r, ok := src.(SkillReader); ok {
			entries = append(entries, readerEntry{source: src, reader: r})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	type loadSkillIn struct {
		Name string `json:"name" jsonschema:"Name of the skill to load"`
		Path string `json:"path,omitempty" jsonschema:"Optional relative path inside the skill directory (defaults to SKILL.md)"`
	}
	return NewFuncTool("load_skill", "Load a skill's SKILL.md instructions or one of its companion resource files by name.", func(ctx context.Context, in loadSkillIn) (string, error) {
		name := strings.TrimSpace(in.Name)
		relPath := strings.TrimSpace(in.Path)
		for _, ent := range entries {
			content, err := ent.reader.ReadSkill(ctx, name, relPath)
			if err != nil {
				if errors.Is(err, ErrSkillNotFound) {
					continue
				}
				return "", err
			}
			if relPath == "" || relPath == "SKILL.md" {
				return formatLoadedSkill(ctx, ent.source, name, content), nil
			}
			return content, nil
		}
		return "", fmt.Errorf("%w: %q", ErrSkillNotFound, name)
	}, FuncToolReadOnly())
}

type skillMetaLookup interface {
	LookupSkill(name string) (SkillMeta, bool)
}

func formatLoadedSkill(ctx context.Context, src SkillSource, name, raw string) string {
	body := stripSkillFrontmatter(raw)
	var meta SkillMeta
	if lk, ok := src.(skillMetaLookup); ok {
		meta, _ = lk.LookupSkill(name)
	} else if list, err := src.List(ctx); err == nil {
		for _, sk := range list {
			if sk.Name == name {
				meta = sk
				break
			}
		}
	}
	var resources []string
	if rl, ok := src.(SkillResourceLister); ok {
		resources, _ = rl.ListSkillResources(ctx, name)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "<skill name=%q>\n", name)
	if meta.Path != "" {
		fmt.Fprintf(&sb, "Base directory: %s\n", filepath.Dir(meta.Path))
	}
	if len(meta.AllowedTools) > 0 {
		fmt.Fprintf(&sb, "Allowed tools: %s\n", strings.Join(meta.AllowedTools, ", "))
	}
	if len(resources) > 0 {
		fmt.Fprintf(&sb, "Companion files (load on demand via load_skill with name and path): %s\n", strings.Join(resources, ", "))
	}
	if meta.Path != "" || len(meta.AllowedTools) > 0 || len(resources) > 0 {
		sb.WriteString("\n")
	}
	sb.WriteString(body)
	if !strings.HasSuffix(body, "\n") && body != "" {
		sb.WriteString("\n")
	}
	sb.WriteString("</skill>")
	return sb.String()
}

func stripSkillFrontmatter(content string) string {
	text := strings.TrimPrefix(content, "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return strings.TrimSpace(text)
	}
	rest := text[4:]
	offset := 0
	for {
		nl := strings.IndexByte(rest[offset:], '\n')
		var line string
		var next int
		if nl < 0 {
			line = rest[offset:]
			next = len(rest)
		} else {
			line = rest[offset : offset+nl]
			next = offset + nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			return strings.TrimSpace(rest[next:])
		}
		if nl < 0 {
			return strings.TrimSpace(text)
		}
		offset = next
	}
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

func (e *Agent) emit(ev Event) {
	e.emitMu.Lock()
	defer e.emitMu.Unlock()
	for _, s := range e.sinks {
		if s != nil {
			s.Emit(ev)
		}
	}
}
