package session

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

// DefaultThreshold is the default compaction trigger ratio of EffectiveWindow.
const DefaultThreshold = 0.80

// Engine owns history projection, automatic/overflow/manual compaction,
// deterministic fallback, and post-run async pre-compaction.
type CompactionEngine struct {
	compactor      Compactor
	trigger        Trigger
	historyView    HistoryView
	tokenEstimator TokenEstimator
	asyncEnabled   atomic.Bool
	async          asyncCoordinator
}

var _ io.Closer = (*CompactionEngine)(nil)

// DefaultEngine constructs the standard session compaction engine:
// threshold-triggered cache-warm summary compaction.
func DefaultCompactionEngine(opts ...CompactionOption) *CompactionEngine {
	base := []CompactionOption{
		WithTrigger(ThresholdTrigger(DefaultThreshold)),
		WithCompactor(&SummaryCompactor{}),
	}
	return NewCompactionEngine(append(base, opts...)...)
}

// NewCompactionEngine constructs a CompactionEngine with safe defaults
// (store.ProjectRecords and DefaultTokenEstimator; compactor and trigger opt-in).
func NewCompactionEngine(opts ...CompactionOption) *CompactionEngine {
	e := &CompactionEngine{}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if e.historyView == nil {
		e.historyView = HistoryViewFunc(func(_ context.Context, records []runtime.Record) ([]runtime.Message, error) {
			return store.ProjectRecords(records), nil
		})
	}
	if e.tokenEstimator == nil {
		e.tokenEstimator = TokenEstimatorFunc(DefaultTokenEstimator)
	}
	return e
}

// CompactionOption configures a CompactionEngine.
type CompactionOption func(*CompactionEngine)

func WithCompactor(c Compactor) CompactionOption {
	return func(e *CompactionEngine) { e.compactor = c }
}
func WithTrigger(t Trigger) CompactionOption { return func(e *CompactionEngine) { e.trigger = t } }
func WithHistoryView(v HistoryView) CompactionOption {
	return func(e *CompactionEngine) { e.historyView = v }
}
func WithTokenEstimator(est TokenEstimator) CompactionOption {
	return func(e *CompactionEngine) { e.tokenEstimator = est }
}
func WithAsync(enabled bool) CompactionOption {
	return func(e *CompactionEngine) { e.asyncEnabled.Store(enabled) }
}

func (e *CompactionEngine) Project(ctx context.Context, records []runtime.Record) ([]runtime.Message, error) {
	return e.historyView.Messages(ctx, records)
}

func (e *CompactionEngine) MaybeCompact(ctx context.Context, req CompactRequest) ([]runtime.Record, *runtime.Usage, error) {
	if e.trigger == nil || e.compactor == nil || len(req.Records) == 0 {
		return req.Records, nil, nil
	}

	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)
	effectiveKeepFrom := e.selectCompactTail(req.Records, req.KeepFrom, effWindow)
	prefix := compactPrefixRecords(req.Records, effectiveKeepFrom)
	if (effectiveKeepFrom == "" || len(prefix) == 0) && req.KeepFrom != "" {
		effectiveKeepFrom = e.selectCompactTail(req.Records, "", effWindow)
		prefix = compactPrefixRecords(req.Records, effectiveKeepFrom)
	}
	if effectiveKeepFrom == "" || len(prefix) == 0 {
		return req.Records, nil, nil
	}
	cState, err := e.buildCompactState(ctx, req, prefix, true)
	if err != nil {
		return req.Records, nil, err
	}
	ok, reason := e.trigger.ShouldCompact(ctx, cState)
	if !ok {
		return req.Records, nil, nil
	}
	recs, _, usage, err := e.executeCompact(ctx, req, cState, effectiveKeepFrom, reason, false, false, false)
	return recs, usage, err
}

func (e *CompactionEngine) ForceCompact(ctx context.Context, req CompactRequest, reason string) ([]runtime.Record, *runtime.Usage, error) {
	if len(req.Records) == 0 {
		return req.Records, nil, nil
	}
	active := store.ActiveWindowRecords(req.Records)
	if !hasCompactablePrefix(active) {
		return req.Records, nil, nil
	}
	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)
	if e.compactor != nil {
		effectiveKeepFrom := e.selectCompactTail(req.Records, req.KeepFrom, effWindow)
		prefix := compactPrefixRecords(req.Records, effectiveKeepFrom)
		if (effectiveKeepFrom == "" || len(prefix) == 0) && req.KeepFrom != "" {
			effectiveKeepFrom = e.selectCompactTail(req.Records, "", effWindow)
			prefix = compactPrefixRecords(req.Records, effectiveKeepFrom)
		}
		if effectiveKeepFrom == "" || len(prefix) == 0 {
			prefix = active
			effectiveKeepFrom = ""
		}
		cState, err := e.buildCompactState(ctx, req, prefix, false)
		if err != nil {
			return req.Records, nil, err
		}
		recs, _, usage, err := e.executeCompact(ctx, req, cState, effectiveKeepFrom, reason, false, true, false)
		if err != nil || len(recs) > len(req.Records) {
			return recs, usage, err
		}
		fbRecs, fbErr := e.fallbackRuleCompact(ctx, req, reason, true)
		return fbRecs, usage, fbErr
	}
	fbRecs, fbErr := e.fallbackRuleCompact(ctx, req, reason, false)
	return fbRecs, nil, fbErr
}

func (e *CompactionEngine) ManualCompact(ctx context.Context, req CompactRequest) (string, error) {
	if e.compactor == nil {
		return "", errors.New("session: compactor is not configured")
	}
	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)
	keepFrom := e.selectCompactTail(req.Records, "", effWindow)
	prefix := compactPrefixRecords(req.Records, keepFrom)
	if keepFrom == "" || len(prefix) == 0 {
		return "", errors.New("session: not enough conversation history to compact")
	}
	cState, err := e.buildCompactState(ctx, req, prefix, req.SameModel)
	if err != nil {
		return "", err
	}
	_, summary, _, err := e.executeCompact(ctx, req, cState, keepFrom, "manual", true, false, req.AcquireLock != nil)
	return summary, err
}

func (e *CompactionEngine) SetAsync(enabled bool) {
	if e != nil {
		e.asyncEnabled.Store(enabled)
	}
}

func (e *CompactionEngine) CancelAsync(sessionID string) {
	if e != nil {
		e.async.cancel(sessionID)
	}
}

func (e *CompactionEngine) Close() error {
	if e == nil {
		return nil
	}
	e.async.close()
	return nil
}

// --- Internal Helpers ---

func (e *CompactionEngine) getAsync() bool {
	return e != nil && e.asyncEnabled.Load()
}

func (e *CompactionEngine) buildCompactState(ctx context.Context, req CompactRequest, prefix []runtime.Record, includeCachePrefix bool) (CompactState, error) {
	msgs, err := e.historyView.Messages(ctx, req.Records)
	if err != nil {
		return CompactState{}, err
	}
	est := e.tokenEstimator.Estimate(req.System, msgs, req.LastUsage)
	if req.LastUsage.PromptTokens() == 0 && len(req.Tools) > 0 {
		est += estimateToolsTokens(req.Tools)
	}
	state := CompactState{
		SessionID:             req.SessionID,
		Model:                 req.ModelName,
		ModelClient:           req.Model,
		ContextWindow:         req.ContextWindow,
		ReservedOutput:        effectiveOutputReserve(req.ContextWindow, req.MaxTokens),
		EstimatedTokens:       est,
		LastUsage:             req.LastUsage,
		Records:               prefix,
		StepsSinceLastCompact: stepsSinceCompact(req.Records),
		IdleDuration:          sessionIdleDuration(req.Records, time.Now()),
		Meta:                  req.Meta,
		System:                req.System,
		Tools:                 req.Tools,
	}
	if includeCachePrefix {
		state.ProjectedMessages = msgs
	}
	return state, nil
}

func (e *CompactionEngine) executeCompact(
	ctx context.Context,
	req CompactRequest,
	cState CompactState,
	keepFrom string,
	reason string,
	propagateErrors bool,
	deferFailedEnd bool,
	commitWithCAS bool,
) ([]runtime.Record, string, *runtime.Usage, error) {
	snapshotLen := len(req.Records)
	tailRecID := ""
	if snapshotLen > 0 {
		tailRecID = req.Records[snapshotLen-1].ID
	}

	runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactStart, SessionID: req.SessionID, Step: req.Step, Status: reason})
	out, cerr := e.compactor.Compact(ctx, cState)
	if cerr != nil {
		kind, retryable := runtime.ClassifyError(cerr)
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventError, SessionID: req.SessionID, Step: req.Step, Error: "compact failed: " + cerr.Error(), ErrorKind: kind, Retryable: retryable})
		if !deferFailedEnd {
			runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: req.SessionID, Step: req.Step, Status: "failed"})
		}
		if propagateErrors {
			return req.Records, "", nil, cerr
		}
		return req.Records, "", nil, nil
	}
	if out.Usage != nil && out.Usage.Total() > 0 {
		u := *out.Usage
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventUsage, SessionID: req.SessionID, Step: req.Step, Usage: &u})
	}
	if strings.TrimSpace(out.Summary) == "" {
		if !deferFailedEnd {
			runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: req.SessionID, Step: req.Step, Status: "skipped"})
		}
		if propagateErrors {
			return req.Records, "", out.Usage, errors.New("session: compactor returned empty summary")
		}
		return req.Records, "", out.Usage, nil
	}

	rec := runtime.Record{
		ID:        uuid.NewString(),
		Kind:      runtime.RecordCompact,
		Summary:   out.Summary,
		KeepFrom:  keepFrom,
		CreatedAt: time.Now(),
		Meta:      out.Meta,
	}

	var (
		records []runtime.Record
		err     error
	)
	if commitWithCAS && req.AcquireLock != nil {
		unlock, lerr := req.AcquireLock(ctx, req.SessionID)
		if lerr != nil {
			err = lerr
		} else {
			curRecords, loadErr := req.Store.Load(ctx, req.SessionID)
			switch {
			case loadErr != nil:
				err = loadErr
			case store.HasActiveSuspension(curRecords):
				err = runtime.ErrSessionSuspended
			case len(curRecords) != snapshotLen || (snapshotLen > 0 && curRecords[snapshotLen-1].ID != tailRecID):
				err = errors.New("session: conversation changed during compaction")
			default:
				records, err = store.AppendRecord(ctx, req.Store, req.SessionID, curRecords, rec)
			}
			unlock()
		}
	} else {
		records, err = store.AppendRecord(ctx, req.Store, req.SessionID, req.Records, rec)
	}

	endStatus := "compacted"
	var compactInfo *runtime.CompactInfo
	if err != nil {
		endStatus = "failed"
	} else {
		afterTokens := 0
		if afterMsgs, perr := e.historyView.Messages(ctx, records); perr == nil {
			afterTokens = e.tokenEstimator.Estimate(req.System, afterMsgs, runtime.Usage{})
		}
		compactInfo = &runtime.CompactInfo{
			BeforeTokens: cState.EstimatedTokens,
			AfterTokens:  afterTokens,
			KeepFrom:     keepFrom,
		}
	}
	runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: req.SessionID, Step: req.Step, Status: endStatus, Compact: compactInfo})
	return records, out.Summary, out.Usage, err
}

func (e *CompactionEngine) selectCompactTail(eff []runtime.Record, explicitKeepFrom string, contextWindow int) string {
	if explicitKeepFrom != "" {
		return explicitKeepFrom
	}
	active := store.ActiveWindowRecords(eff)
	var userIndices []int
	for i, r := range active {
		if r.Kind == runtime.RecordMessage && r.Message != nil && r.Message.Role == runtime.RoleUser {
			userIndices = append(userIndices, i)
		}
	}
	if len(userIndices) >= 2 {
		budget := contextWindow / 6
		if budget <= 0 {
			budget = 16_000
		}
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
				if active[j].Kind == runtime.RecordMessage && active[j].Message != nil {
					turnTokens += e.tokenEstimator.Estimate(runtime.SystemPrompt{}, []runtime.Message{*active[j].Message}, runtime.Usage{})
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
	for i := len(active) - 1; i >= 1; i-- {
		r := active[i]
		if r.Kind == runtime.RecordMessage && r.Message != nil && r.Message.Role != runtime.RoleTool && hasCompactablePrefix(active[:i]) {
			return r.ID
		}
	}
	return ""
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

func hasCompactablePrefix(records []runtime.Record) bool {
	for _, r := range records {
		if r.Kind == runtime.RecordMessage && r.Message != nil {
			return true
		}
	}
	return false
}

func compactPrefixRecords(records []runtime.Record, keepFrom string) []runtime.Record {
	if keepFrom == "" {
		return nil
	}
	prefix := activeRecordsBefore(store.ActiveWindowRecords(records), keepFrom)
	if !hasCompactablePrefix(prefix) {
		return nil
	}
	return prefix
}

func stepsSinceCompact(records []runtime.Record) int {
	n := 0
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == runtime.RecordCompact {
			break
		}
		if records[i].Kind == runtime.RecordMessage && records[i].Message != nil && records[i].Message.Role == runtime.RoleAssistant {
			n++
		}
	}
	return n
}

func sessionIdleDuration(records []runtime.Record, now time.Time) time.Duration {
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind != runtime.RecordMessage && r.Kind != runtime.RecordCompact {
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

func estimateToolsTokens(tools []runtime.ToolSpec) int {
	tokens := 0
	for _, t := range tools {
		tokens += runtime.EstimateTextTokens(t.Name) + runtime.EstimateTextTokens(t.Description) + len(t.InputSchema)/4 + 16
	}
	return tokens
}
