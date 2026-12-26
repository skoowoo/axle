package runtime

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (e *Agent) maybeCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	model string,
	sysPrompt SystemPrompt,
	tools []ToolSpec,
	records []Record,
	lastUsage Usage,
	meta map[string]any,
	keepFrom string,
) ([]Record, *Usage, error) {
	if e.compactTrigger == nil && e.compactor == nil {
		return records, nil, nil
	}

	if len(records) == 0 {
		return records, nil, nil
	}

	// L1: Zero-cost micro-compaction (prune older large tool outputs before invoking LLM).
	if cw := e.ContextWindow(); cw > 0 {
		msgs, perr := e.historyView.Project(ctx, records)
		if perr == nil {
			est := e.tokenEstimator.Estimate(sysPrompt, msgs, lastUsage)
			if lastUsage.PromptTokens() == 0 && len(tools) > 0 {
				est += estimateToolsTokens(tools)
			}
			pruneThreshold := int(float64(cw) * DefaultPruneSoftRatio)
			if DefaultPruneMaxTokens > 0 && pruneThreshold > DefaultPruneMaxTokens {
				pruneThreshold = DefaultPruneMaxTokens
			}
			if pruneThreshold > 0 && est >= pruneThreshold {
				if cutoff := selectPruneCutoff(records, keepFrom); cutoff != "" {
					if pruned, aerr := appendRecord(ctx, store, sessionID, records, Record{
						ID:        uuid.NewString(),
						Kind:      RecordPrune,
						PruneUpTo: cutoff,
						CreatedAt: time.Now(),
					}); aerr == nil {
						records = pruned
						// Re-estimate with pruned projection; lastUsage is now stale.
						lastUsage = Usage{}
					}
				}
			}
		}
	}

	if e.compactTrigger == nil || e.compactor == nil {
		return records, nil, nil
	}

	effectiveKeepFrom := selectCompactTail(records, keepFrom, e.ContextWindow())
	prefix := recordsBefore(records, effectiveKeepFrom)
	if len(prefix) == 0 {
		return records, nil, nil
	}
	msgs, err := e.historyView.Project(ctx, records)
	if err != nil {
		return records, nil, err
	}
	est := e.tokenEstimator.Estimate(sysPrompt, msgs, lastUsage)
	if lastUsage.PromptTokens() == 0 && len(tools) > 0 {
		est += estimateToolsTokens(tools)
	}
	cState := CompactState{
		SessionID:             sessionID,
		Model:                 model,
		ContextWindow:         e.ContextWindow(),
		EstimatedTokens:       est,
		LastUsage:             lastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(records),
		Meta:                  meta,
	}
	ok, reason := e.compactTrigger.ShouldCompact(ctx, cState)
	if !ok {
		return records, nil, nil
	}
	return e.runCompact(ctx, store, sessionID, step, sysPrompt, records, cState, effectiveKeepFrom, reason)
}

func (e *Agent) forceCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	model string,
	sysPrompt SystemPrompt,
	tools []ToolSpec,
	records []Record,
	lastUsage Usage,
	meta map[string]any,
	keepFrom string,
	reason string,
) ([]Record, *Usage, error) {
	if e.compactor == nil {
		return records, nil, nil
	}
	effectiveKeepFrom := selectCompactTail(records, keepFrom, e.ContextWindow())
	prefix := recordsBefore(records, effectiveKeepFrom)
	if len(prefix) == 0 {
		// Nothing before tail; compact everything up to the current records.
		prefix = records
		effectiveKeepFrom = ""
	}
	if len(prefix) == 0 {
		return records, nil, nil
	}
	msgs, err := e.historyView.Project(ctx, records)
	if err != nil {
		return records, nil, err
	}
	est := e.tokenEstimator.Estimate(sysPrompt, msgs, lastUsage)
	if lastUsage.PromptTokens() == 0 && len(tools) > 0 {
		est += estimateToolsTokens(tools)
	}
	cState := CompactState{
		SessionID:             sessionID,
		Model:                 model,
		ContextWindow:         e.ContextWindow(),
		EstimatedTokens:       est,
		LastUsage:             lastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(records),
		Meta:                  meta,
	}
	return e.runCompact(ctx, store, sessionID, step, sysPrompt, records, cState, effectiveKeepFrom, reason)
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
	if e.compactor == nil {
		return "", errors.New("axle: compactor is not configured")
	}
	keepFrom := selectCompactTail(records, "", e.ContextWindow())
	prefix := recordsBefore(records, keepFrom)
	if len(prefix) == 0 {
		prefix = records
		keepFrom = ""
	}
	out, err := e.compactor.Compact(ctx, CompactState{
		SessionID:     sessionID,
		Model:         model,
		ContextWindow: e.ContextWindow(),
		Records:       prefix,
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out.Summary) == "" {
		return "", errors.New("axle: compactor returned empty summary")
	}
	_, err = appendRecord(ctx, store, sessionID, records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordCompact,
		Summary:   out.Summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	})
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
func selectCompactTail(eff []Record, explicitKeepFrom string, contextWindow int) string {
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
				turnTokens += DefaultTokenEstimator(SystemPrompt{}, []Message{*active[j].Message}, Usage{})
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
