package session

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

const defaultAsyncCompactTimeout = 2 * time.Minute

// ScheduleAsync triggers a non-blocking post-run background pre-compaction
// while the prompt cache is still warm.
func (e *CompactionEngine) ScheduleAsync(ctx context.Context, req CompactRequest) {
	if !e.getAsync() || e.compactor == nil || e.trigger == nil || req.Store == nil || len(req.Records) == 0 {
		return
	}
	if store.HasActiveSuspension(req.Records) {
		return
	}
	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)
	keepFrom := e.selectCompactTail(req.Records, "", effWindow)
	prefix := compactPrefixRecords(req.Records, keepFrom)
	if keepFrom == "" || len(prefix) == 0 {
		return
	}
	cState, err := e.buildCompactState(ctx, req, prefix, true)
	if err != nil {
		return
	}
	shouldPreCompact, _ := e.trigger.ShouldCompact(ctx, cState)
	if !shouldPreCompact {
		return
	}

	snapshotLen := len(req.Records)
	tailRecID := req.Records[snapshotLen-1].ID
	prefixCopy := make([]runtime.Record, len(prefix))
	copy(prefixCopy, prefix)
	cState.Records = prefixCopy
	if len(cState.ProjectedMessages) > 0 {
		projCopy := make([]runtime.Message, len(cState.ProjectedMessages))
		copy(projCopy, cState.ProjectedMessages)
		cState.ProjectedMessages = projCopy
	}
	if len(cState.Tools) > 0 {
		toolsCopy := make([]runtime.ToolSpec, len(cState.Tools))
		copy(toolsCopy, cState.Tools)
		cState.Tools = toolsCopy
	}
	metaCopy := map[string]any{}
	maps.Copy(metaCopy, cState.Meta)
	cState.Meta = metaCopy

	stStore := req.Store
	sessionID := req.SessionID
	sysPrompt := req.System
	beforeTokens := cState.EstimatedTokens
	sink := runtime.EventSinkFromContext(ctx)
	acquireLock := req.AcquireLock

	e.async.start(sessionID, func(bgCtx context.Context) {
		if sink != nil {
			bgCtx = runtime.WithRunContext(bgCtx, runtime.RunInfo{SessionID: sessionID}, sink)
		}
		out, cerr := e.compactor.Compact(bgCtx, cState)
		if cerr != nil || bgCtx.Err() != nil || strings.TrimSpace(out.Summary) == "" {
			return
		}
		unlock := func() {}
		if acquireLock != nil {
			var lerr error
			unlock, lerr = acquireLock(bgCtx, sessionID)
			if lerr != nil {
				return
			}
		}
		curRecords, lerr := stStore.Load(bgCtx, sessionID)
		if lerr != nil || len(curRecords) != snapshotLen || curRecords[snapshotLen-1].ID != tailRecID || store.HasActiveSuspension(curRecords) {
			unlock()
			return
		}
		meta := map[string]any{"async": true}
		if len(out.Meta) > 0 {
			maps.Copy(meta, out.Meta)
		}
		updated, aerr := store.AppendRecord(bgCtx, stStore, sessionID, curRecords, runtime.Record{
			ID:        uuid.NewString(),
			Kind:      runtime.RecordCompact,
			Summary:   out.Summary,
			KeepFrom:  keepFrom,
			CreatedAt: time.Now(),
			Meta:      meta,
		})
		unlock()
		if aerr != nil {
			return
		}

		afterTokens := 0
		if afterMsgs, perr := e.historyView.Messages(bgCtx, updated); perr == nil {
			afterTokens = e.tokenEstimator.Estimate(sysPrompt, afterMsgs, runtime.Usage{})
		}
		if out.Usage != nil && out.Usage.Total() > 0 {
			u := *out.Usage
			runtime.Emit(bgCtx, runtime.Event{Type: runtime.EventUsage, SessionID: sessionID, Usage: &u})
		}
		runtime.Emit(bgCtx, runtime.Event{
			Type:      runtime.EventCompactStart,
			SessionID: sessionID,
			Status:    "async",
		})
		runtime.Emit(bgCtx, runtime.Event{
			Type:      runtime.EventCompactEnd,
			SessionID: sessionID,
			Status:    "compacted",
			Compact: &runtime.CompactInfo{
				BeforeTokens: beforeTokens,
				AfterTokens:  afterTokens,
				KeepFrom:     keepFrom,
			},
		})
	})
}

// --- Internal Async Coordinator ---

type asyncEntry struct {
	gen    uint64
	cancel context.CancelFunc
}

type asyncCoordinator struct {
	mu      sync.Mutex
	closed  bool
	nextGen uint64
	entries map[string]asyncEntry
	wg      sync.WaitGroup
}

func (m *asyncCoordinator) cancel(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	entry, ok := m.entries[sessionID]
	if ok {
		delete(m.entries, sessionID)
	}
	m.mu.Unlock()
	if ok && entry.cancel != nil {
		entry.cancel()
	}
}

func (m *asyncCoordinator) start(sessionID string, fn func(ctx context.Context)) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if m.entries == nil {
		m.entries = map[string]asyncEntry{}
	}
	prev, hadPrev := m.entries[sessionID]
	m.nextGen++
	gen := m.nextGen
	bgCtx, cancel := context.WithTimeout(context.Background(), defaultAsyncCompactTimeout)
	m.entries[sessionID] = asyncEntry{gen: gen, cancel: cancel}
	m.wg.Add(1)
	m.mu.Unlock()

	if hadPrev && prev.cancel != nil {
		prev.cancel()
	}

	go func() {
		defer m.wg.Done()
		defer func() {
			cancel()
			m.mu.Lock()
			if cur, ok := m.entries[sessionID]; ok && cur.gen == gen {
				delete(m.entries, sessionID)
			}
			m.mu.Unlock()
		}()
		fn(bgCtx)
	}()
}

func (m *asyncCoordinator) close() {
	m.mu.Lock()
	m.closed = true
	entries := m.entries
	m.entries = nil
	m.mu.Unlock()

	for _, e := range entries {
		if e.cancel != nil {
			e.cancel()
		}
	}
	m.wg.Wait()
}
