package session

import (
	"context"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

// ServiceConfig configures an autonomous session.Service.
type ServiceConfig struct {
	Store         runtime.SessionStore
	Engine        Engine
	DefaultMeta   runtime.SessionMeta
	DefaultModel  string
	Model         runtime.Model
	ContextWindow func() int
	MaxTokens     int
	AsyncCompact  bool
}

// Service is Axle's autonomous session subsystem owner: it manages storage,
// per-session locking, history projection, synchronous/overflow/manual/async
// compaction, pending batch checkpoints, forking, and deletion.
type Service struct {
	store         runtime.SessionStore
	engine        Engine
	defaultMeta   runtime.SessionMeta
	defaultModel  string
	model         runtime.Model
	contextWindow func() int
	maxTokens     int
	locks         lockTable

	prefixMu    sync.RWMutex
	prefixes    map[string]cachedPrefix
	prefixOrder []string
}

const maxCachedPrefixes = 256

type cachedPrefix struct {
	system runtime.SystemPrompt
	tools  []runtime.ToolSpec
}

// NewService constructs an autonomous session Service with safe defaults
// (in-memory store and passthrough projection when omitted).
func NewService(cfg ServiceConfig) *Service {
	st := cfg.Store
	if st == nil {
		st = store.NewMemoryStore()
	}
	eng := cfg.Engine
	if eng == nil {
		eng = NewCompactionEngine()
	}
	s := &Service{
		store:         st,
		engine:        eng,
		defaultMeta:   cfg.DefaultMeta,
		defaultModel:  cfg.DefaultModel,
		model:         cfg.Model,
		contextWindow: cfg.ContextWindow,
		maxTokens:     cfg.MaxTokens,
		prefixes:      map[string]cachedPrefix{},
	}
	if cfg.AsyncCompact {
		s.SetAsyncCompaction(true)
	}
	return s
}

func (s *Service) Store() runtime.SessionStore {
	if s == nil {
		return nil
	}
	return s.store
}

func (s *Service) Engine() Engine {
	if s == nil {
		return nil
	}
	return s.engine
}

func (s *Service) DefaultMeta() runtime.SessionMeta {
	if s == nil {
		return runtime.SessionMeta{}
	}
	return s.mergeMeta(s.defaultModel, nil)
}

func (s *Service) SetAsyncCompaction(enabled bool) {
	if s == nil {
		return
	}
	if ae, ok := s.engine.(AsyncEngine); ok {
		ae.SetAsync(enabled)
	}
}

func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	if c, ok := s.engine.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// WithLock acquires the non-reentrant per-session lock and invokes fn. Callers
// should keep fn brief (store mutations/snapshots) and avoid holding this lock
// across slow external LLM calls or callbacks that may re-enter Service on the
// same session.
func (s *Service) WithLock(ctx context.Context, sessionID string, fn func() error) error {
	if fn == nil {
		return nil
	}
	if s == nil {
		return fn()
	}
	release, err := s.locks.acquire(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

func (s *Service) cancelAsync(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	if ae, ok := s.engine.(AsyncEngine); ok {
		ae.CancelAsync(sessionID)
	}
}

func (s *Service) flushStagedIfIdle(sessionID string, st runtime.SessionStore, sys runtime.SystemPrompt) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" || st == nil {
		return
	}
	sae, ok := s.engine.(StagedAsyncEngine)
	if !ok {
		return
	}
	sae.TryFlushStaged(context.Background(), CompactRequest{
		Store:          st,
		SessionID:      sessionID,
		System:         sys,
		TryAcquireLock: s.locks.tryAcquire,
	})
}

// OpenOptions configures opening one locked Conversation handle for a run.
type OpenOptions struct {
	Model         string
	ContextWindow int // optional per-run override; <=0 uses Service default
	Meta          map[string]any
	Ephemeral     bool
	Store         runtime.SessionStore // optional per-run store override
	MustExist     bool
	AllowPending  bool
}

// Open admits sessionID, acquires the per-session lock (preserving any
// in-flight parallel background compaction), loads active records, flushes any
// already-staged compaction, and returns a scoped Conversation handle.
// Callers must invoke the returned release function when the run ends.
func (s *Service) Open(ctx context.Context, requestedID string, opts OpenOptions) (*Conversation, func(), error) {
	st := s.store
	ephemeral := opts.Ephemeral
	if opts.Store != nil {
		st = opts.Store
	} else if ephemeral {
		st = store.NewMemoryStore()
	}

	model := strings.TrimSpace(opts.Model)
	if model == "" || model == "default" {
		model = s.defaultModel
	}

	sessionID := strings.TrimSpace(requestedID)
	release := func() {}
	var err error
	if !ephemeral && sessionID != "" {
		release, err = s.locks.acquire(ctx, sessionID)
		if err != nil {
			return nil, nil, err
		}
	}

	if opts.MustExist {
		if sessionID == "" {
			release()
			return nil, nil, fmt.Errorf("%w: session id is required", store.ErrSessionNotFound)
		}
	} else {
		createdID, oerr := st.OpenOrCreate(ctx, sessionID, s.mergeMeta(model, opts.Meta))
		if oerr != nil {
			release()
			return nil, nil, oerr
		}
		createdID = strings.TrimSpace(createdID)
		if !ephemeral && createdID != "" && createdID != sessionID {
			release()
			release, err = s.locks.acquire(ctx, createdID)
			if err != nil {
				return nil, nil, err
			}
		}
		sessionID = createdID
	}

	records, err := st.Load(ctx, sessionID)
	if err != nil {
		release()
		return nil, nil, err
	}
	if opts.MustExist && len(records) == 0 {
		release()
		return nil, nil, fmt.Errorf("%w: %q", store.ErrSessionNotFound, sessionID)
	}
	pending := store.ActivePending(records)
	if !opts.AllowPending && pending != nil {
		release()
		return nil, nil, runtime.ErrSessionSuspended
	}
	if opts.AllowPending && pending != nil && strings.TrimSpace(opts.Model) == "" && pending.Model != "" {
		model = pending.Model
	}

	pref := s.getPrefix(sessionID)
	conv := &Conversation{
		svc:           s,
		store:         st,
		sessionID:     sessionID,
		model:         model,
		contextWindow: opts.ContextWindow,
		meta:          cloneMeta(opts.Meta),
		ephemeral:     ephemeral,
		records:       records,
		pending:       pending,
		lastSys:       pref.system,
		lastTools:     pref.tools,
	}
	if pending != nil {
		conv.keepFrom = latestUserRecordID(records)
	} else if !ephemeral {
		_, _, _ = conv.FlushStaged(ctx)
	}
	rawRelease := release
	wrappedRelease := func() {
		rawRelease()
		if !ephemeral {
			s.flushStagedIfIdle(sessionID, st, conv.lastSys)
		}
	}
	return conv, wrappedRelease, nil
}

// Pending returns the unresolved PendingAction for sessionID, or (nil, nil).
func (s *Service) Pending(ctx context.Context, sessionID string) (*runtime.PendingAction, error) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil, nil
	}
	recs, err := s.store.Load(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	cp := store.ActivePending(recs)
	if cp == nil {
		return nil, nil
	}
	act := cp.Action
	return &act, nil
}

// CancelPending resolves an active suspension with cancelled tool results so new runs can proceed.
func (s *Service) CancelPending(ctx context.Context, sessionID, reason string) error {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return runtime.ErrNoPendingAction
	}
	return s.WithLock(ctx, sessionID, func() error {
		recs, err := s.store.Load(ctx, sessionID)
		if err != nil {
			return err
		}
		cp := store.ActivePending(recs)
		if cp == nil {
			return runtime.ErrNoPendingAction
		}
		if strings.TrimSpace(reason) == "" {
			reason = "suspended action cancelled"
		}
		recs, err = store.AppendRecord(ctx, s.store, sessionID, recs, runtime.Record{
			ID:          uuid.NewString(),
			Kind:        runtime.RecordResume,
			ResumeToken: cp.Action.Token,
			CreatedAt:   time.Now(),
			Meta:        map[string]any{"cancelled": true, "reason": reason},
		})
		if err != nil {
			return err
		}
		blocks := cancelledResultBlocks(cp, reason)
		msg := runtime.Message{
			ID:        uuid.NewString(),
			Role:      runtime.RoleTool,
			Blocks:    blocks,
			CreatedAt: time.Now(),
		}
		_, err = store.AppendRecord(ctx, s.store, sessionID, recs, runtime.Record{
			ID:        uuid.NewString(),
			Kind:      runtime.RecordMessage,
			Message:   &msg,
			CreatedAt: msg.CreatedAt,
		})
		return err
	})
}

func (s *Service) getContextWindow() int {
	if s != nil && s.contextWindow != nil {
		return s.contextWindow()
	}
	return 0
}

func (s *Service) setPrefix(sessionID string, sys runtime.SystemPrompt, tools []runtime.ToolSpec) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	tCopy := make([]runtime.ToolSpec, len(tools))
	copy(tCopy, tools)
	s.prefixMu.Lock()
	if s.prefixes == nil {
		s.prefixes = map[string]cachedPrefix{}
	}
	if _, exists := s.prefixes[sessionID]; !exists {
		if len(s.prefixOrder) >= maxCachedPrefixes {
			evict := s.prefixOrder[0]
			s.prefixOrder = s.prefixOrder[1:]
			delete(s.prefixes, evict)
		}
		s.prefixOrder = append(s.prefixOrder, sessionID)
	}
	s.prefixes[sessionID] = cachedPrefix{system: sys, tools: tCopy}
	s.prefixMu.Unlock()
}

func (s *Service) clearPrefix(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	s.prefixMu.Lock()
	if _, exists := s.prefixes[sessionID]; exists {
		delete(s.prefixes, sessionID)
		for i, id := range s.prefixOrder {
			if id == sessionID {
				s.prefixOrder = append(s.prefixOrder[:i], s.prefixOrder[i+1:]...)
				break
			}
		}
	}
	s.prefixMu.Unlock()
}

func (s *Service) getPrefix(sessionID string) cachedPrefix {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return cachedPrefix{}
	}
	s.prefixMu.RLock()
	p := s.prefixes[sessionID]
	s.prefixMu.RUnlock()
	return p
}

func (s *Service) mergeMeta(model string, runMeta map[string]any) runtime.SessionMeta {
	sm := runtime.SessionMeta{
		Cwd:   s.defaultMeta.Cwd,
		Model: model,
	}
	if sm.Model == "" {
		sm.Model = s.defaultMeta.Model
	}
	if len(s.defaultMeta.Meta) > 0 || len(runMeta) > 0 {
		sm.Meta = make(map[string]any, len(s.defaultMeta.Meta)+len(runMeta))
		maps.Copy(sm.Meta, s.defaultMeta.Meta)
		maps.Copy(sm.Meta, runMeta)
	}
	return sm
}

// --- Scoped Conversation Handle ---

// Conversation is a locked, per-run session handle implementing
// runtime.Conversation, runtime.Compactor, and runtime.Checkpointer.
type Conversation struct {
	svc           *Service
	store         runtime.SessionStore
	sessionID     string
	model         string
	contextWindow int
	meta          map[string]any
	ephemeral     bool

	records   []runtime.Record
	pending   *runtime.PendingBatch
	keepFrom  string
	lastUsage runtime.Usage
	lastSys   runtime.SystemPrompt
	lastTools []runtime.ToolSpec
}

func (c *Conversation) SessionID() string           { return c.sessionID }
func (c *Conversation) Store() runtime.SessionStore { return c.store }

// ContextWindow returns the effective context window for this run, preferring
// any per-run override over the Service default.
func (c *Conversation) ContextWindow() int {
	if c != nil && c.contextWindow > 0 {
		return c.contextWindow
	}
	if c != nil {
		return c.svc.getContextWindow()
	}
	return 0
}

// SetContextWindow overrides the context window for this Conversation handle.
func (c *Conversation) SetContextWindow(tokens int) {
	if c != nil && tokens > 0 {
		c.contextWindow = tokens
	}
}

func (c *Conversation) Messages(ctx context.Context) ([]runtime.Message, error) {
	return c.svc.engine.Project(ctx, c.records)
}

func (c *Conversation) Append(ctx context.Context, msgs ...runtime.Message) error {
	for i := range msgs {
		m := msgs[i]
		if m.ID == "" {
			m.ID = uuid.NewString()
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = time.Now()
		}
		steerMode := m.SteerMode
		recID := uuid.NewString()
		updated, err := store.AppendRecord(ctx, c.store, c.sessionID, c.records, runtime.Record{
			ID:        recID,
			Kind:      runtime.RecordMessage,
			Message:   &m,
			SteerMode: steerMode,
			CreatedAt: m.CreatedAt,
		})
		if err != nil {
			return err
		}
		c.records = updated
		if m.Role == runtime.RoleUser {
			c.keepFrom = recID
		}
	}
	return nil
}

func (c *Conversation) MaybeCompact(ctx context.Context, lastUsage runtime.Usage) (runtime.Usage, error) {
	if lastUsage.Total() > 0 {
		c.lastUsage = lastUsage
	}
	req := c.compactRequest(c.keepFrom)
	updated, cu, err := c.svc.engine.MaybeCompact(ctx, req)
	var used runtime.Usage
	if cu != nil {
		used = *cu
	}
	if err != nil {
		return used, err
	}
	if len(updated) > len(c.records) {
		c.records = updated
		// Advance past the pinned turn boundary so a long single turn can
		// compact again later without spinning on the same KeepFrom.
		c.keepFrom = ""
	}
	return used, nil
}

func (c *Conversation) Shrink(ctx context.Context, reason string) (bool, runtime.Usage, error) {
	prevLen := len(c.records)
	req := c.compactRequest(c.keepFrom)
	updated, cu, err := c.svc.engine.ForceCompact(ctx, req, reason)
	var used runtime.Usage
	if cu != nil {
		used = *cu
	}
	if err != nil {
		return false, used, err
	}
	if len(updated) > prevLen {
		c.records = updated
		c.keepFrom = ""
		return true, used, nil
	}
	return false, used, nil
}

func (c *Conversation) ObserveStep(sys runtime.SystemPrompt, tools []runtime.ToolSpec, usage runtime.Usage) {
	if usage.Total() > 0 {
		c.lastUsage = usage
	}
	if sys.StaticPrefix != "" || len(tools) > 0 {
		c.lastSys = sys
		c.lastTools = append([]runtime.ToolSpec(nil), tools...)
		if !c.ephemeral {
			c.svc.setPrefix(c.sessionID, sys, tools)
		}
	}
}

func (c *Conversation) Pending() *runtime.PendingBatch {
	if c.pending == nil {
		return nil
	}
	cp := *c.pending
	return &cp
}

func (c *Conversation) Suspend(ctx context.Context, batch runtime.PendingBatch) error {
	cp := batch
	updated, err := store.AppendRecord(ctx, c.store, c.sessionID, c.records, runtime.Record{
		ID:        uuid.NewString(),
		Kind:      runtime.RecordSuspend,
		Pending:   &cp,
		CreatedAt: time.Now(),
	})
	if err != nil {
		return err
	}
	c.records = updated
	c.pending = &cp
	return nil
}

func (c *Conversation) ResolvePending(ctx context.Context, token string, meta map[string]any) error {
	updated, err := store.AppendRecord(ctx, c.store, c.sessionID, c.records, runtime.Record{
		ID:          uuid.NewString(),
		Kind:        runtime.RecordResume,
		ResumeToken: token,
		CreatedAt:   time.Now(),
		Meta:        meta,
	})
	if err != nil {
		return err
	}
	c.records = updated
	c.pending = nil
	return nil
}

// FlushStaged commits any completed background compaction staged for this
// session while the Conversation holds the per-session lock.
func (c *Conversation) FlushStaged(ctx context.Context) (bool, runtime.Usage, error) {
	if c == nil || c.ephemeral {
		return false, runtime.Usage{}, nil
	}
	sae, ok := c.svc.engine.(StagedAsyncEngine)
	if !ok {
		return false, runtime.Usage{}, nil
	}
	prevLen := len(c.records)
	updated, cu, err := sae.FlushStaged(ctx, c.compactRequest(""))
	var used runtime.Usage
	if cu != nil {
		used = *cu
	}
	if err != nil {
		return false, used, err
	}
	if len(updated) > prevLen {
		c.records = updated
		c.keepFrom = ""
		return true, used, nil
	}
	return false, used, nil
}

// ScheduleAsync schedules post-run background pre-compaction when enabled.
func (c *Conversation) ScheduleAsync(ctx context.Context) {
	if c == nil || c.ephemeral {
		return
	}
	ae, ok := c.svc.engine.(AsyncEngine)
	if !ok {
		return
	}
	ae.ScheduleAsync(ctx, c.compactRequest(""))
}

func (c *Conversation) compactRequest(keepFrom string) CompactRequest {
	return CompactRequest{
		Store:          c.store,
		SessionID:      c.sessionID,
		Model:          c.model,
		ModelClient:    c.svc.model,
		ContextWindow:  c.ContextWindow(),
		MaxTokens:      c.svc.maxTokens,
		System:         c.lastSys,
		Tools:          c.lastTools,
		Records:        c.records,
		LastUsage:      c.lastUsage,
		Meta:           c.meta,
		KeepFrom:       keepFrom,
		SameModel:      c.model == c.svc.defaultModel,
		AllowAsync:     !c.ephemeral,
		AcquireLock:    c.svc.locks.acquire,
		TryAcquireLock: c.svc.locks.tryAcquire,
	}
}

func latestUserRecordID(records []runtime.Record) string {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == runtime.RecordMessage && records[i].Message != nil && records[i].Message.Role == runtime.RoleUser {
			return records[i].ID
		}
	}
	return ""
}

func cancelledResultBlocks(cp *runtime.PendingBatch, reason string) []runtime.ContentBlock {
	completed := make(map[string]runtime.ToolResult, len(cp.Completed)+1+len(cp.Remaining))
	for _, r := range cp.Completed {
		completed[r.ToolCallID] = r
	}
	cancel := func(c runtime.ToolCall) {
		completed[c.ID] = runtime.ToolResult{
			ToolCallID: c.ID,
			Name:       c.Name,
			Content:    "cancelled: " + reason,
			IsError:    true,
		}
	}
	cancel(cp.Action.ToolCall)
	for _, rem := range cp.Remaining {
		cancel(rem)
	}
	seen := make(map[string]bool, len(completed))
	out := make([]runtime.ContentBlock, 0, len(completed))
	for _, id := range cp.OriginalOrder {
		if r, ok := completed[id]; ok {
			rc := r
			out = append(out, runtime.ContentBlock{Type: runtime.BlockToolResult, ToolResult: &rc})
			seen[id] = true
		}
	}
	for id, r := range completed {
		if !seen[id] {
			rc := r
			out = append(out, runtime.ContentBlock{Type: runtime.BlockToolResult, ToolResult: &rc})
		}
	}
	return out
}

func cloneMeta(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]any, len(src))
	maps.Copy(out, src)
	return out
}
