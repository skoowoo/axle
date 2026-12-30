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

func effectiveOutputReserve(contextWindow, maxTokens int) int {
	if contextWindow <= 0 {
		return 0
	}
	if maxTokens > 0 {
		return min(maxTokens, contextWindow/4)
	}
	return min(DefaultOutputReserveTokens, contextWindow/5)
}

func effectiveContextWindow(contextWindow, maxTokens int) int {
	if contextWindow <= 0 {
		return 0
	}
	return contextWindow - effectiveOutputReserve(contextWindow, maxTokens)
}

func (a *Agent) buildCompactState(ctx context.Context, req compactRequest, prefix []Record, includeCachePrefix bool) (CompactState, error) {
	msgs, err := a.historyView.Messages(ctx, req.records)
	if err != nil {
		return CompactState{}, err
	}
	est := a.tokenEstimator.Estimate(req.sysPrompt, msgs, req.lastUsage)
	if req.lastUsage.PromptTokens() == 0 && len(req.tools) > 0 {
		est += estimateToolsTokens(req.tools)
	}
	cw := a.ContextWindow()
	state := CompactState{
		SessionID:             req.sessionID,
		Model:                 req.model,
		ContextWindow:         cw,
		ReservedOutput:        effectiveOutputReserve(cw, a.maxTokens),
		EstimatedTokens:       est,
		LastUsage:             req.lastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(req.records),
		IdleDuration:          sessionIdleDuration(req.records, time.Now()),
		Meta:                  req.meta,
		System:                req.sysPrompt,
		Tools:                 req.tools,
		Stream:                a.compactionStreamFunc(req.sessionID, req.step),
	}
	if includeCachePrefix {
		state.ProjectedMessages = msgs
	}
	return state, nil
}

// compactionStreamFunc builds a StreamFunc that routes compaction model calls
// through the Agent's current LLMProvider, ModelInterceptors, and RetryPolicy.
func (a *Agent) compactionStreamFunc(sessionID string, step int) StreamFunc {
	return func(ctx context.Context, req ModelRequest) (ModelStream, error) {
		prov := a.live.getLLMProvider()
		if prov == nil {
			return nil, errors.New("axle: provider is not configured")
		}
		return a.openStreamWithRetry(ctx, sessionID, step, a.wrapModelStream(prov.Stream), req)
	}
}

func (a *Agent) maybeCompact(ctx context.Context, req compactRequest) ([]Record, *Usage, error) {
	if a.compactTrigger == nil || a.compactor == nil || len(req.records) == 0 {
		return req.records, nil, nil
	}

	effWindow := effectiveContextWindow(a.ContextWindow(), a.maxTokens)
	effectiveKeepFrom := a.selectCompactTail(req.records, req.keepFrom, effWindow)
	prefix := compactPrefixRecords(req.records, effectiveKeepFrom)
	if effectiveKeepFrom == "" || len(prefix) == 0 {
		return req.records, nil, nil
	}
	cState, err := a.buildCompactState(ctx, req, prefix, true)
	if err != nil {
		return req.records, nil, err
	}
	ok, reason := a.compactTrigger.ShouldCompact(ctx, cState)
	if !ok {
		return req.records, nil, nil
	}
	recs, _, usage, err := a.executeCompact(ctx, req.store, req.sessionID, req.step, req.sysPrompt, req.records, cState, effectiveKeepFrom, reason, false, false)
	return recs, usage, err
}

func (a *Agent) forceCompact(ctx context.Context, req compactRequest, reason string) ([]Record, *Usage, error) {
	if len(req.records) == 0 {
		return req.records, nil, nil
	}
	effWindow := effectiveContextWindow(a.ContextWindow(), a.maxTokens)
	if a.compactor != nil {
		effectiveKeepFrom := a.selectCompactTail(req.records, req.keepFrom, effWindow)
		prefix := compactPrefixRecords(req.records, effectiveKeepFrom)
		if (effectiveKeepFrom == "" || len(prefix) == 0) && req.keepFrom != "" {
			// Nothing precedes the explicit tail (e.g. a long single-turn tool loop);
			// select an in-turn non-tool boundary so compaction still preserves a live tail.
			effectiveKeepFrom = a.selectCompactTail(req.records, "", effWindow)
			prefix = compactPrefixRecords(req.records, effectiveKeepFrom)
		}
		if effectiveKeepFrom == "" || len(prefix) == 0 {
			// Last-resort overflow recovery when a single oversized message fills
			// the entire window and no smaller tail boundary exists.
			prefix = req.records
			effectiveKeepFrom = ""
		}
		// Never include ProjectedMessages on context overflow; the live prompt already overflowed.
		cState, err := a.buildCompactState(ctx, req, prefix, false)
		if err != nil {
			return req.records, nil, err
		}
		// Defer EventCompactEnd on LLM failure/empty so fallbackRuleCompact completes the same lifecycle once.
		recs, _, usage, err := a.executeCompact(ctx, req.store, req.sessionID, req.step, req.sysPrompt, req.records, cState, effectiveKeepFrom, reason, false, true)
		if err != nil || len(recs) > len(req.records) {
			return recs, usage, err
		}
		fbRecs, fbErr := a.fallbackRuleCompact(ctx, req, reason, true)
		return fbRecs, usage, fbErr
	}
	fbRecs, fbErr := a.fallbackRuleCompact(ctx, req, reason, false)
	return fbRecs, nil, fbErr
}

// fallbackRuleCompact provides a zero-model deterministic emergency compaction
// path so context-overflow recovery never deadlocks when LLM summarization is
// unconfigured or fails. When startEmitted is true, EventCompactStart was
// already emitted for this attempt and fallbackRuleCompact closes that single lifecycle.
func (a *Agent) fallbackRuleCompact(ctx context.Context, req compactRequest, reason string, startEmitted bool) ([]Record, error) {
	closeFailedIfStarted := func() {
		if startEmitted {
			a.emit(ctx, Event{Type: EventCompactEnd, SessionID: req.sessionID, Step: req.step, Status: "failed"})
		}
	}

	beforeTokens := 0
	if st, err := a.buildCompactState(ctx, req, req.records, false); err == nil {
		beforeTokens = st.EstimatedTokens
	}

	// Deterministic structural truncation keeping the recent tail and
	// preserving any prior checkpoint plus recall pointers for dropped turns.
	active := ActiveWindowRecords(req.records)
	if len(active) <= 1 {
		closeFailedIfStarted()
		return req.records, nil
	}

	keepFrom := a.selectRuleFallbackKeepFrom(active, req.keepFrom)
	if keepFrom == "" {
		closeFailedIfStarted()
		return req.records, nil
	}
	dropped := activeRecordsBefore(active, keepFrom)
	if len(dropped) == 0 {
		closeFailedIfStarted()
		return req.records, nil
	}
	summary := buildRuleFallbackSummary(dropped)
	if strings.TrimSpace(summary) == "" {
		closeFailedIfStarted()
		return req.records, nil
	}

	if !startEmitted {
		a.emit(ctx, Event{Type: EventCompactStart, SessionID: req.sessionID, Step: req.step, Status: "rule_fallback"})
	}
	records, err := appendRecord(ctx, req.store, req.sessionID, req.records, Record{
		ID:        uuid.NewString(),
		Kind:      RecordCompact,
		Summary:   summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta: map[string]any{
			"compactor": "rule_fallback",
			"reason":    reason,
		},
	})
	endStatus := "compacted"
	var compactInfo *CompactInfo
	if err != nil {
		endStatus = "failed"
	} else {
		afterTokens := 0
		if afterMsgs, perr := a.historyView.Messages(ctx, records); perr == nil {
			afterTokens = a.tokenEstimator.Estimate(req.sysPrompt, afterMsgs, Usage{})
		}
		compactInfo = &CompactInfo{
			BeforeTokens: beforeTokens,
			AfterTokens:  afterTokens,
			KeepFrom:     keepFrom,
		}
	}
	a.emit(ctx, Event{Type: EventCompactEnd, SessionID: req.sessionID, Step: req.step, Status: endStatus, Compact: compactInfo})
	return records, err
}

// selectRuleFallbackKeepFrom chooses an aggressive cut boundary for emergency
// overflow recovery. When explicitKeepFrom (typically the current user turn)
// drops at least one earlier active record, it is honored directly so the retry
// keeps the current request while shedding maximum prior context; details remain
// retrievable via recall_history.
func (a *Agent) selectRuleFallbackKeepFrom(active []Record, explicitKeepFrom string) string {
	// Honor explicitKeepFrom if it drops at least one active message/checkpoint.
	if explicitKeepFrom != "" {
		for i, r := range active {
			if r.ID == explicitKeepFrom && i > 0 {
				return explicitKeepFrom
			}
		}
	}
	// Prefer a user-turn boundary in the newer half of active records.
	var userIndices []int
	for i, r := range active {
		if r.Kind == RecordMessage && r.Message != nil && r.Message.Role == RoleUser {
			userIndices = append(userIndices, i)
		}
	}
	if len(userIndices) >= 2 {
		pick := userIndices[len(userIndices)/2]
		if pick == 0 {
			pick = userIndices[len(userIndices)-1]
		}
		if pick > 0 {
			return active[pick].ID
		}
	}
	// Fall back to dropping the older half of active records (preferring a non-tool boundary).
	mid := len(active) / 2
	if mid < 1 {
		mid = 1
	}
	for i := mid; i < len(active); i++ {
		if active[i].Kind == RecordMessage && active[i].Message != nil && active[i].Message.Role != RoleTool {
			return active[i].ID
		}
	}
	if mid < len(active) {
		return active[mid].ID
	}
	return ""
}

func activeRecordsBefore(active []Record, keepFrom string) []Record {
	for i, r := range active {
		if r.ID == keepFrom {
			return active[:i]
		}
	}
	return nil
}

func buildRuleFallbackSummary(dropped []Record) string {
	var sb strings.Builder
	sb.WriteString("## Emergency Rule-Based Compaction\n")
	sb.WriteString("- Earlier context was compacted deterministically because model summarization was unavailable. Use recall_history with record_id or query to recover exact earlier details.\n")

	// Preserve any prior checkpoint summary (bounded so an oversized checkpoint cannot re-trigger overflow).
	const maxPrevChars = 4000
	for _, r := range dropped {
		if r.Kind == RecordCompact && strings.TrimSpace(r.Summary) != "" {
			prev := strings.TrimSpace(r.Summary)
			if len(prev) > maxPrevChars {
				prev = prev[:AlignUTF8End(prev, maxPrevChars)] + "\n...[truncated]"
			}
			sb.WriteString("\n## Preserved Previous Checkpoint\n")
			sb.WriteString(prev)
			sb.WriteString("\n")
			break
		}
	}

	var userPointers []string
	droppedAssistants := 0
	droppedTools := 0
	for _, r := range dropped {
		if r.Kind != RecordMessage || r.Message == nil {
			continue
		}
		switch r.Message.Role {
		case RoleUser:
			preview := compactOneLinePreview(r.Message.Text(), 120)
			if preview != "" {
				userPointers = append(userPointers, fmt.Sprintf("- record_id=%s (seq %d): %s", r.ID, r.Seq, preview))
			}
		case RoleAssistant:
			droppedAssistants++
		case RoleTool:
			droppedTools++
		}
	}

	if len(userPointers) > 0 {
		const maxPointers = 12
		if len(userPointers) > maxPointers {
			userPointers = userPointers[len(userPointers)-maxPointers:]
		}
		sb.WriteString("\n## Dropped Earlier Turns (Recall Pointers)\n")
		for _, p := range userPointers {
			sb.WriteString(p + "\n")
		}
	}
	if droppedAssistants > 0 || droppedTools > 0 {
		fmt.Fprintf(&sb, "\n- Omitted %d assistant message(s) and %d tool result(s) (recoverable via recall_history).\n", droppedAssistants, droppedTools)
	}
	return strings.TrimSpace(sb.String())
}

func compactOneLinePreview(s string, maxRunes int) string {
	flat := strings.Join(strings.Fields(s), " ")
	runes := []rune(flat)
	if len(runes) <= maxRunes {
		return flat
	}
	return string(runes[:maxRunes]) + "…"
}

// executeCompact runs a.compactor, emits compact lifecycle/usage events, and appends
// RecordCompact. When propagateErrors is false (automatic in-loop compaction),
// compactor errors degrade gracefully without aborting the run.
func (a *Agent) executeCompact(
	ctx context.Context,
	store SessionStore,
	sessionID string,
	step int,
	sysPrompt SystemPrompt,
	records []Record,
	cState CompactState,
	keepFrom string,
	reason string,
	propagateErrors bool,
	deferFailedEnd bool,
) ([]Record, string, *Usage, error) {
	a.emit(ctx, Event{Type: EventCompactStart, SessionID: sessionID, Step: step, Status: reason})
	out, cerr := a.compactor.Compact(ctx, cState)
	if cerr != nil {
		kind, retryable := ClassifyError(cerr)
		a.emit(ctx, Event{Type: EventError, SessionID: sessionID, Step: step, Error: "compact failed: " + cerr.Error(), ErrorKind: kind, Retryable: retryable})
		if !deferFailedEnd {
			a.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Step: step, Status: "failed"})
		}
		if propagateErrors {
			return records, "", nil, cerr
		}
		return records, "", nil, nil
	}
	if out.Usage != nil && out.Usage.Total() > 0 {
		u := *out.Usage
		a.emit(ctx, Event{Type: EventUsage, SessionID: sessionID, Step: step, Usage: &u})
	}
	if strings.TrimSpace(out.Summary) == "" {
		if !deferFailedEnd {
			a.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Step: step, Status: "skipped"})
		}
		if propagateErrors {
			return records, "", out.Usage, errors.New("axle: compactor returned empty summary")
		}
		return records, "", out.Usage, nil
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
		if afterMsgs, perr := a.historyView.Messages(ctx, records); perr == nil {
			afterTokens = a.tokenEstimator.Estimate(sysPrompt, afterMsgs, Usage{})
		}
		compactInfo = &CompactInfo{
			BeforeTokens: cState.EstimatedTokens,
			AfterTokens:  afterTokens,
			KeepFrom:     keepFrom,
		}
	}
	a.emit(ctx, Event{Type: EventCompactEnd, SessionID: sessionID, Step: step, Status: endStatus, Compact: compactInfo})
	return records, out.Summary, out.Usage, err
}

func (a *Agent) Compact(ctx context.Context, sessionID, model string) (string, error) {
	store := a.sessions
	if sessionID == "" {
		return "", errors.New("axle: session id is required")
	}
	a.asyncCompact.cancel(sessionID)
	unlock, err := a.locks.acquire(ctx, sessionID)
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
	if a.compactor == nil {
		return "", errors.New("axle: compactor is not configured")
	}
	resolvedModel := a.resolveModel(model)
	effWindow := effectiveContextWindow(a.ContextWindow(), a.maxTokens)
	keepFrom := a.selectCompactTail(records, "", effWindow)
	prefix := compactPrefixRecords(records, keepFrom)
	if keepFrom == "" || len(prefix) == 0 {
		return "", errors.New("axle: not enough conversation history to compact")
	}

	// Assemble the session's current SystemPrompt and ToolSpecs so manual /compact
	// matches the active conversation prefix and reuses warm prompt caches when
	// compacting on the same model.
	var (
		sysPrompt SystemPrompt
		specs     []ToolSpec
	)
	includeCachePrefix := resolvedModel == a.model
	if includeCachePrefix {
		runSkills := a.Skills(ctx)
		var projectCtx string
		if a.projectContext != nil {
			projectCtx = a.projectContext.Load(ctx, a.cwd)
		}
		tools, terr := a.resolveTools(ctx, 1, sessionID, store, nil)
		if terr != nil {
			return "", terr
		}
		specs = make([]ToolSpec, 0, len(tools))
		for _, t := range tools {
			specs = append(specs, t.Spec())
		}
		sysPrompt, err = a.promptComposer.Compose(ctx, PromptState{
			Cwd:                a.cwd,
			ExtraWritableDirs:  a.extraWritableDirs,
			Instructions:       a.instructions,
			ProjectContext:     projectCtx,
			Skills:             runSkills,
			Tools:              specs,
			MaxToolConcurrency: a.budgets.maxToolConcurrency,
		})
		if err != nil {
			return "", err
		}
	}

	cState, err := a.buildCompactState(ctx, compactRequest{
		store:     store,
		sessionID: sessionID,
		model:     resolvedModel,
		sysPrompt: sysPrompt,
		tools:     specs,
		records:   records,
	}, prefix, includeCachePrefix)
	if err != nil {
		return "", err
	}
	_, summary, _, err := a.executeCompact(ctx, store, sessionID, 0, sysPrompt, records, cState, keepFrom, "manual", true, false)
	return summary, err
}

// selectCompactTail picks a clean tail boundary for KeepFrom so compaction always
// preserves a verbatim tail (~1/6 of effective window along RoleUser boundaries when
// >= 2 user turns exist, falling back to the latest non-tool message on single-turn
// sessions). Returns "" only when active history has nothing before a valid tail.
func (a *Agent) selectCompactTail(eff []Record, explicitKeepFrom string, contextWindow int) string {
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
	if len(userIndices) >= 2 {
		budget := contextWindow / 6
		if budget <= 0 {
			budget = 16_000
		}
		estimator := a.tokenEstimator
		if estimator == nil {
			estimator = TokenEstimatorFunc(DefaultTokenEstimator)
		}
		// Walk backwards over user turns while remaining within tail token budget,
		// always leaving at least the earliest active turn (userIndices[0]) to summarize.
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
	// Fewer than 2 user turns in the active window: keep the latest non-tool message
	// as the verbatim tail as long as at least one message or checkpoint precedes it.
	for i := len(active) - 1; i >= 1; i-- {
		r := active[i]
		if r.Kind == RecordMessage && r.Message != nil && r.Message.Role != RoleTool && hasCompactablePrefix(active[:i]) {
			return r.ID
		}
	}
	return ""
}

func hasCompactablePrefix(records []Record) bool {
	for _, r := range records {
		if (r.Kind == RecordMessage && r.Message != nil) || (r.Kind == RecordCompact && strings.TrimSpace(r.Summary) != "") {
			return true
		}
	}
	return false
}

func compactPrefixRecords(records []Record, keepFrom string) []Record {
	if keepFrom == "" {
		return nil
	}
	prefix := activeRecordsBefore(ActiveWindowRecords(records), keepFrom)
	if !hasCompactablePrefix(prefix) {
		return nil
	}
	return prefix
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

func sessionIdleDuration(records []Record, now time.Time) time.Duration {
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind != RecordMessage && r.Kind != RecordCompact {
			continue
		}
		if r.CreatedAt.IsZero() {
			continue
		}
		d := now.Sub(r.CreatedAt)
		if d < 0 {
			return 0
		}
		return d
	}
	return 0
}

const defaultAsyncCompactTimeout = 2 * time.Minute

type asyncCompactEntry struct {
	gen    uint64
	cancel context.CancelFunc
}

type asyncCompactManager struct {
	mu      sync.Mutex
	closed  bool
	nextGen uint64
	entries map[string]asyncCompactEntry
	wg      sync.WaitGroup
}

func (m *asyncCompactManager) cancel(sessionID string) {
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

func (m *asyncCompactManager) start(sessionID string, fn func(ctx context.Context)) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if m.entries == nil {
		m.entries = map[string]asyncCompactEntry{}
	}
	prev, hadPrev := m.entries[sessionID]
	m.nextGen++
	gen := m.nextGen
	bgCtx, cancel := context.WithTimeout(context.Background(), defaultAsyncCompactTimeout)
	m.entries[sessionID] = asyncCompactEntry{gen: gen, cancel: cancel}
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

func (m *asyncCompactManager) close() {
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

// scheduleAsyncCompact triggers a non-blocking post-run background pre-compaction
// while the prompt cache is still warm. It snapshots state under the caller's
// session lock, executes LLM summarization lock-free, and persists the checkpoint
// only if the session tail has not advanced since the snapshot.
func (a *Agent) scheduleAsyncCompact(ctx context.Context, req compactRequest) {
	if !a.live.getAsyncCompaction() || a.compactor == nil || a.compactTrigger == nil || len(req.records) == 0 {
		return
	}
	if activeCheckpoint(req.records) != nil {
		return
	}
	effWindow := effectiveContextWindow(a.ContextWindow(), a.maxTokens)
	keepFrom := a.selectCompactTail(req.records, "", effWindow)
	prefix := compactPrefixRecords(req.records, keepFrom)
	if keepFrom == "" || len(prefix) == 0 {
		return
	}
	cState, err := a.buildCompactState(ctx, req, prefix, true)
	if err != nil {
		return
	}
	shouldPreCompact, _ := a.compactTrigger.ShouldCompact(ctx, cState)
	if !shouldPreCompact {
		return
	}

	// Copy slices so the background goroutine operates on an immutable snapshot.
	snapshotLen := len(req.records)
	tailRecID := req.records[snapshotLen-1].ID
	prefixCopy := make([]Record, len(prefix))
	copy(prefixCopy, prefix)
	cState.Records = prefixCopy
	if len(cState.ProjectedMessages) > 0 {
		projCopy := make([]Message, len(cState.ProjectedMessages))
		copy(projCopy, cState.ProjectedMessages)
		cState.ProjectedMessages = projCopy
	}
	if len(cState.Tools) > 0 {
		toolsCopy := make([]ToolSpec, len(cState.Tools))
		copy(toolsCopy, cState.Tools)
		cState.Tools = toolsCopy
	}
	cState.Meta = cloneMeta(cState.Meta)

	store := req.store
	sessionID := req.sessionID
	sysPrompt := req.sysPrompt
	beforeTokens := cState.EstimatedTokens

	a.asyncCompact.start(sessionID, func(bgCtx context.Context) {
		out, cerr := a.compactor.Compact(bgCtx, cState)
		if cerr != nil || bgCtx.Err() != nil || strings.TrimSpace(out.Summary) == "" {
			return
		}
		unlock, lerr := a.locks.acquire(bgCtx, sessionID)
		if lerr != nil {
			return
		}
		curRecords, lerr := store.Load(bgCtx, sessionID)
		if lerr != nil || len(curRecords) != snapshotLen || curRecords[snapshotLen-1].ID != tailRecID || activeCheckpoint(curRecords) != nil {
			unlock()
			return
		}
		meta := map[string]any{"async": true}
		if len(out.Meta) > 0 {
			maps.Copy(meta, out.Meta)
		}
		updated, aerr := appendRecord(bgCtx, store, sessionID, curRecords, Record{
			ID:        uuid.NewString(),
			Kind:      RecordCompact,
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
		if afterMsgs, perr := a.historyView.Messages(bgCtx, updated); perr == nil {
			afterTokens = a.tokenEstimator.Estimate(sysPrompt, afterMsgs, Usage{})
		}
		if out.Usage != nil && out.Usage.Total() > 0 {
			u := *out.Usage
			a.emit(bgCtx, Event{Type: EventUsage, SessionID: sessionID, Usage: &u})
		}
		a.emit(bgCtx, Event{
			Type:      EventCompactEnd,
			SessionID: sessionID,
			Status:    "compacted",
			Compact: &CompactInfo{
				BeforeTokens: beforeTokens,
				AfterTokens:  afterTokens,
				KeepFrom:     keepFrom,
			},
		})
	})
}
