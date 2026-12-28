package runtime

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

type compactRequest struct {
	store     SessionStore
	sessionID string
	step      int
	model     string
	sysPrompt SystemPrompt
	tools     []ToolSpec
	records   []Record
	lastUsage Usage
	meta      map[string]any
	keepFrom  string
}

func (e *Agent) buildCompactState(ctx context.Context, req compactRequest, prefix []Record) (CompactState, error) {
	msgs, err := e.historyView.Project(ctx, req.records)
	if err != nil {
		return CompactState{}, err
	}
	est := e.tokenEstimator.Estimate(req.sysPrompt, msgs, req.lastUsage)
	if req.lastUsage.PromptTokens() == 0 && len(req.tools) > 0 {
		est += estimateToolsTokens(req.tools)
	}
	return CompactState{
		SessionID:             req.sessionID,
		Model:                 req.model,
		ContextWindow:         e.ContextWindow(),
		EstimatedTokens:       est,
		LastUsage:             req.lastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(req.records),
		Meta:                  req.meta,
		Stream:                e.compactionStreamFunc(req.sessionID, req.step),
	}, nil
}

// compactionStreamFunc builds a StreamFunc that routes compaction model calls
// through the Agent's current Provider, ModelInterceptors, and RetryPolicy.
func (e *Agent) compactionStreamFunc(sessionID string, step int) StreamFunc {
	return func(ctx context.Context, req ModelRequest) (ModelStream, error) {
		e.mu.RLock()
		prov := e.provider
		e.mu.RUnlock()
		if prov == nil {
			return nil, errors.New("axle: provider is not configured")
		}
		return e.openStreamWithRetry(ctx, sessionID, step, e.wrapModelStream(prov.Stream), req)
	}
}

func (e *Agent) maybeCompact(ctx context.Context, req compactRequest) ([]Record, *Usage, error) {
	if e.compactTrigger == nil || e.compactor == nil || len(req.records) == 0 {
		return req.records, nil, nil
	}

	// L1: Zero-cost micro-compaction (prune older large tool outputs before invoking LLM).
	if cw := e.ContextWindow(); cw > 0 {
		if st, perr := e.buildCompactState(ctx, req, req.records); perr == nil {
			pruneThreshold := int(float64(cw) * DefaultPruneSoftRatio)
			if DefaultPruneMaxTokens > 0 && pruneThreshold > DefaultPruneMaxTokens {
				pruneThreshold = DefaultPruneMaxTokens
			}
			if pruneThreshold > 0 && st.EstimatedTokens >= pruneThreshold {
				if cutoff := selectPruneCutoff(req.records, req.keepFrom); cutoff != "" {
					if pruned, aerr := appendRecord(ctx, req.store, req.sessionID, req.records, Record{
						ID:        uuid.NewString(),
						Kind:      RecordPrune,
						PruneUpTo: cutoff,
						CreatedAt: time.Now(),
					}); aerr == nil {
						req.records = pruned
						// Re-estimate with pruned projection; lastUsage is now stale.
						req.lastUsage = Usage{}
					}
				}
			}
		}
	}

	effectiveKeepFrom := e.selectCompactTail(req.records, req.keepFrom, e.ContextWindow())
	prefix := recordsBefore(req.records, effectiveKeepFrom)
	if len(prefix) == 0 {
		return req.records, nil, nil
	}
	cState, err := e.buildCompactState(ctx, req, prefix)
	if err != nil {
		return req.records, nil, err
	}
	ok, reason := e.compactTrigger.ShouldCompact(ctx, cState)
	if !ok {
		return req.records, nil, nil
	}
	return e.runCompact(ctx, req.store, req.sessionID, req.step, req.sysPrompt, req.records, cState, effectiveKeepFrom, reason)
}

func (e *Agent) forceCompact(ctx context.Context, req compactRequest, reason string) ([]Record, *Usage, error) {
	if e.compactor == nil || len(req.records) == 0 {
		return req.records, nil, nil
	}
	effectiveKeepFrom := e.selectCompactTail(req.records, req.keepFrom, e.ContextWindow())
	prefix := recordsBefore(req.records, effectiveKeepFrom)
	if len(prefix) == 0 {
		// Nothing before tail; compact everything up to the current records.
		prefix = req.records
		effectiveKeepFrom = ""
	}
	cState, err := e.buildCompactState(ctx, req, prefix)
	if err != nil {
		return req.records, nil, err
	}
	return e.runCompact(ctx, req.store, req.sessionID, req.step, req.sysPrompt, req.records, cState, effectiveKeepFrom, reason)
}

func (e *Agent) runCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	sysPrompt SystemPrompt,
	records []Record,
	cState CompactState,
	keepFrom string,
	reason string,
) ([]Record, *Usage, error) {
	e.emit(ctx, Event{Type: EventCompactStart, SessionID: sessionID, Step: step, Status: reason})
	out, cerr := e.compactor.Compact(ctx, cState)
	if cerr != nil {
		kind, retryable := ClassifyError(cerr)
		e.emit(ctx, Event{Type: EventError, SessionID: sessionID, Step: step, Error: "compact failed: " + cerr.Error(), ErrorKind: kind, Retryable: retryable})
		e.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Step: step, Status: "failed"})
		return records, nil, nil
	}
	if out.Usage != nil && out.Usage.Total() > 0 {
		u := *out.Usage
		e.emit(ctx, Event{Type: EventUsage, SessionID: sessionID, Step: step, Usage: &u})
	}
	if strings.TrimSpace(out.Summary) == "" {
		e.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Step: step, Status: "skipped"})
		return records, out.Usage, nil
	}
	records, err := appendRecord(ctx, store, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordCompact,
		Summary:   out.Summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	})
	endStatus := "compacted"
	var compactInfo *CompactInfo
	if err != nil {
		endStatus = "failed"
	} else {
		afterTokens := 0
		if afterMsgs, perr := e.historyView.Project(ctx, records); perr == nil {
			afterTokens = e.tokenEstimator.Estimate(sysPrompt, afterMsgs, Usage{})
		}
		compactInfo = &CompactInfo{
			BeforeTokens: cState.EstimatedTokens,
			AfterTokens:  afterTokens,
			KeepFrom:     keepFrom,
		}
	}
	e.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Step: step, Status: endStatus, Compact: compactInfo})
	return records, out.Usage, err
}

func (e *Agent) Compact(ctx context.Context, sessionID, model string) (string, error) {
	store := e.sessions
	if sessionID == "" {
		return "", errors.New("axle: session id is required")
	}
	unlock, err := e.lockSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	defer unlock()

	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if activeCheckpoint(records) != nil {
		return "", ErrSessionSuspended
	}
	if e.compactor == nil {
		return "", errors.New("axle: compactor is not configured")
	}
	resolvedModel := e.resolveModel(model)
	keepFrom := e.selectCompactTail(records, "", e.ContextWindow())
	prefix := recordsBefore(records, keepFrom)
	if len(prefix) == 0 {
		prefix = records
		keepFrom = ""
	}
	cState, err := e.buildCompactState(ctx, compactRequest{
		store:     store,
		sessionID: sessionID,
		model:     resolvedModel,
		records:   records,
	}, prefix)
	if err != nil {
		return "", err
	}
	e.emit(ctx, Event{Type: EventCompactStart, SessionID: sessionID, Status: "manual"})
	out, err := e.compactor.Compact(ctx, cState)
	if err != nil {
		kind, retryable := ClassifyError(err)
		e.emit(ctx, Event{Type: EventError, SessionID: sessionID, Error: "compact failed: " + err.Error(), ErrorKind: kind, Retryable: retryable})
		e.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Status: "failed"})
		return "", err
	}
	if out.Usage != nil && out.Usage.Total() > 0 {
		u := *out.Usage
		e.emit(ctx, Event{Type: EventUsage, SessionID: sessionID, Usage: &u})
	}
	if strings.TrimSpace(out.Summary) == "" {
		e.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Status: "skipped"})
		return "", errors.New("axle: compactor returned empty summary")
	}
	records, err = appendRecord(ctx, store, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordCompact,
		Summary:   out.Summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	})
	var compactInfo *CompactInfo
	endStatus := "compacted"
	if err != nil {
		endStatus = "failed"
	} else {
		afterTokens := 0
		if afterMsgs, perr := e.historyView.Project(ctx, records); perr == nil {
			afterTokens = e.tokenEstimator.Estimate(SystemPrompt{}, afterMsgs, Usage{})
		}
		compactInfo = &CompactInfo{
			BeforeTokens: cState.EstimatedTokens,
			AfterTokens:  afterTokens,
			KeepFrom:     keepFrom,
		}
	}
	e.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Status: endStatus, Compact: compactInfo})
	return out.Summary, err
}

// selectPruneCutoff returns the newest RoleTool record ID outside the protected live tail
// that contains an unpruned large tool output, or "" if nothing new can be pruned.
func selectPruneCutoff(eff []Record, keepFrom string) string {
	lastCompactIdx := -1
	lastPruneIdx := -1
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].Kind == RecordCompact && lastCompactIdx < 0 {
			lastCompactIdx = i
		}
		if eff[i].Kind == RecordPrune && lastPruneIdx < 0 && eff[i].PruneUpTo != "" {
			for j := i - 1; j >= 0; j-- {
				if eff[j].ID == eff[i].PruneUpTo {
					lastPruneIdx = j
					break
				}
			}
		}
	}

	// Protect the most recent 2 tool results (and anything from keepFrom onwards).
	protectedIdx := len(eff)
	if keepFrom != "" {
		for i := len(eff) - 1; i >= 0; i-- {
			if eff[i].ID == keepFrom {
				protectedIdx = i
				break
			}
		}
	}
	toolSeen := 0
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].Kind == RecordMessage && eff[i].Message != nil && eff[i].Message.Role == RoleTool {
			toolSeen++
			if toolSeen == 2 && i < protectedIdx {
				protectedIdx = i
				break
			}
		}
	}

	cutoff := ""
	for i := max(lastCompactIdx+1, lastPruneIdx+1); i < protectedIdx; i++ {
		r := eff[i]
		if r.Kind != RecordMessage || r.Message == nil || r.Message.Role != RoleTool {
			continue
		}
		for _, b := range r.Message.Blocks {
			if b.Type == BlockToolResult && b.ToolResult != nil {
				if len(b.ToolResult.TextContent()) >= DefaultPruneMinChars || b.ToolResult.HasImages() {
					cutoff = r.ID
					break
				}
			}
		}
	}
	return cutoff
}

// selectCompactTail picks a RoleUser boundary for KeepFrom so recent turns stay verbatim
// after compaction (~15% of contextWindow, aligned to clean user turn boundaries).
func (e *Agent) selectCompactTail(eff []Record, explicitKeepFrom string, contextWindow int) string {
	if explicitKeepFrom != "" {
		return explicitKeepFrom
	}
	active := ActiveWindowRecords(eff)
	var userIndices []int
	for i, r := range active {
		if r.Kind == RecordMessage && r.Message != nil && r.Message.Role == RoleUser {
			userIndices = append(userIndices, i)
		}
	}
	// Keep at least 1 older turn to summarize; if <= 2 user turns, compact all of them.
	if len(userIndices) <= 2 {
		return ""
	}
	budget := contextWindow / 6
	if budget <= 0 {
		budget = 16_000
	}
	estimator := e.tokenEstimator
	if estimator == nil {
		estimator = TokenEstimatorFunc(DefaultTokenEstimator)
	}
	// Walk backwards over user turns while remaining within tail token budget.
	chosen := userIndices[len(userIndices)-1]
	tokens := 0
	for ui := len(userIndices) - 1; ui >= 1; ui-- {
		from := userIndices[ui]
		to := len(active)
		if ui+1 < len(userIndices) {
			to = userIndices[ui+1]
		}
		turnTokens := 0
		for j := from; j < to; j++ {
			if active[j].Kind == RecordMessage && active[j].Message != nil {
				turnTokens += estimator.Estimate(SystemPrompt{}, []Message{*active[j].Message}, Usage{})
			}
		}
		if tokens+turnTokens > budget && ui < len(userIndices)-1 {
			break
		}
		tokens += turnTokens
		chosen = from
	}
	return active[chosen].ID
}

func recordsBefore(records []Record, keepFrom string) []Record {
	if keepFrom == "" {
		return records
	}
	for i, r := range records {
		if r.ID == keepFrom {
			return records[:i]
		}
	}
	return records
}

func isContextOverflow(err error) bool {
	if kind, _ := ClassifyError(err); kind == ErrKindContextOverflow {
		return true
	}
	var ov interface{ IsContextOverflow() bool }
	return errors.As(err, &ov) && ov.IsContextOverflow()
}

func stepsSinceCompact(records []Record) int {
	n := 0
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordCompact {
			break
		}
		if records[i].Kind == RecordMessage && records[i].Message != nil && records[i].Message.Role == RoleAssistant {
			n++
		}
	}
	return n
}
