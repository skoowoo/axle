package session

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

// DefaultSyncThreshold is the fixed synchronous safety-net compaction ratio of EffectiveWindow.
const DefaultSyncThreshold = 0.80

// CompactionEngine owns history projection and Axle's two compaction pipelines:
//
//  1. Episode-aware async pipeline (ScheduleAsync + ManualCompact): adaptive
//     lower-threshold background chapter segmentation & summarization running
//     in parallel with active chat turns (also invoked synchronously by
//     ManualCompact).
//  2. Synchronous safety-net pipeline (MaybeCompact + ForceCompact): fixed 80%
//     threshold backstop that adopts/joins async work first, runs fast
//     single-pass compaction if still needed, and falls back to deterministic
//     rule truncation on context overflow.
type CompactionEngine struct {
	compactor      Compactor
	segmenter      EpisodeSegmenter
	trigger        Trigger
	asyncTrigger   Trigger
	historyView    HistoryView
	tokenEstimator TokenEstimator
	asyncEnabled   atomic.Bool
	async          asyncCoordinator
}

var _ io.Closer = (*CompactionEngine)(nil)

// DefaultCompactionEngine constructs the standard session compaction engine:
// adaptive episode-aware background compaction backed by a fixed 80%
// synchronous safety net and cache-warm rolling summarization.
func DefaultCompactionEngine(opts ...CompactionOption) *CompactionEngine {
	base := []CompactionOption{
		WithTrigger(ThresholdTrigger(DefaultSyncThreshold)),
		WithAsyncTrigger(AdaptiveAsyncTrigger()),
		WithEpisodeSegmenter(&ModelEpisodeSegmenter{}),
		WithCompactor(&SummaryCompactor{}),
	}
	return NewCompactionEngine(append(base, opts...)...)
}

// NewCompactionEngine constructs a CompactionEngine with safe defaults
// (store.ProjectRecords and DefaultTokenEstimator; compactor, segmenter, and triggers opt-in).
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
func WithEpisodeSegmenter(s EpisodeSegmenter) CompactionOption {
	return func(e *CompactionEngine) { e.segmenter = s }
}
func WithTrigger(t Trigger) CompactionOption {
	return func(e *CompactionEngine) { e.trigger = t }
}
func WithAsyncTrigger(t Trigger) CompactionOption {
	return func(e *CompactionEngine) { e.asyncTrigger = t }
}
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

// --- Pipeline 2: Synchronous Safety-Net & Overflow Compaction ---

type syncCompactOpts struct {
	reason            string
	allowCacheWarm    bool
	allowFullWindow   bool
	allowRuleFallback bool
}

func (e *CompactionEngine) MaybeCompact(ctx context.Context, req CompactRequest) ([]runtime.Record, *runtime.Usage, error) {
	if e.compactor == nil || (e.trigger == nil && e.asyncTrigger == nil) || len(req.Records) == 0 {
		return req.Records, nil, nil
	}

	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)
	_, prefix := e.resolveSyncSplit(req.Records, req.KeepFrom, effWindow, false)
	if len(prefix) == 0 {
		return req.Records, nil, nil
	}

	var totalUsage runtime.Usage
	if e.trigger != nil {
		cState, err := e.buildCompactState(ctx, req, prefix, true)
		if err != nil {
			return req.Records, nil, err
		}
		ok, reason := e.trigger.ShouldCompact(ctx, cState)
		if ok {
			// 1. Adopt an already-staged async compaction in 0ms.
			if adopted, done, u, aerr := e.tryAdoptAsyncAtWatermark(ctx, &req, effWindow); aerr != nil || done {
				if u != nil {
					totalUsage.Add(*u)
				}
				return adopted, usagePtrOrNil(totalUsage), aerr
			} else if u != nil {
				totalUsage.Add(*u)
			}

			// 2. Join an in-flight async compaction rather than starting a duplicate LLM call.
			if e.async.waitInFlight(ctx, req.SessionID) {
				if adopted, done, u, aerr := e.tryAdoptAsyncAtWatermark(ctx, &req, effWindow); aerr != nil || done {
					if u != nil {
						totalUsage.Add(*u)
					}
					return adopted, usagePtrOrNil(totalUsage), aerr
				} else if u != nil {
					totalUsage.Add(*u)
				}
			}

			// 3. Still above synchronous threshold: run fast single-pass sync compaction.
			recs, usage, err := e.runSyncCompact(ctx, req, syncCompactOpts{
				reason:            reason,
				allowCacheWarm:    true,
				allowFullWindow:   false,
				allowRuleFallback: false,
			})
			if usage != nil {
				totalUsage.Add(*usage)
			}
			return recs, usagePtrOrNil(totalUsage), err
		}
	}

	// Below synchronous threshold: kick off parallel episode-aware background compaction.
	if req.AllowAsync && e.getAsync() && req.Store != nil {
		asyncReq := req
		asyncReq.KeepFrom = ""
		e.ScheduleAsync(ctx, asyncReq)
	}
	return req.Records, nil, nil
}

func (e *CompactionEngine) ForceCompact(ctx context.Context, req CompactRequest, reason string) ([]runtime.Record, *runtime.Usage, error) {
	return e.runSyncCompact(ctx, req, syncCompactOpts{
		reason:            reason,
		allowCacheWarm:    false,
		allowFullWindow:   true,
		allowRuleFallback: true,
	})
}

func (e *CompactionEngine) runSyncCompact(ctx context.Context, req CompactRequest, opts syncCompactOpts) ([]runtime.Record, *runtime.Usage, error) {
	if len(req.Records) == 0 {
		return req.Records, nil, nil
	}
	active := store.ActiveWindowRecords(req.Records)
	if !hasCompactablePrefix(active) {
		return req.Records, nil, nil
	}
	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)

	if e.compactor != nil {
		keepFrom, prefix := e.resolveSyncSplit(req.Records, req.KeepFrom, effWindow, opts.allowFullWindow)
		if len(prefix) > 0 {
			cState, err := e.buildCompactState(ctx, req, prefix, opts.allowCacheWarm)
			if err != nil {
				return req.Records, nil, err
			}
			cState.KeepFrom = keepFrom
			cState.KeepFromRole, cState.KeepFromPreview = recordRoleAndPreview(active, keepFrom, 80)

			recs, _, usage, err := e.executeCompact(ctx, req, cState, keepFrom, opts.reason, opts.allowRuleFallback)
			if err != nil || len(recs) > len(req.Records) {
				return recs, usage, err
			}
			if opts.allowRuleFallback {
				fbRecs, fbErr := e.fallbackRuleCompact(ctx, req, opts.reason, true)
				return fbRecs, usage, fbErr
			}
			return recs, usage, nil
		}
	}

	if opts.allowRuleFallback {
		fbRecs, fbErr := e.fallbackRuleCompact(ctx, req, opts.reason, false)
		return fbRecs, nil, fbErr
	}
	return req.Records, nil, nil
}

func (e *CompactionEngine) resolveSyncSplit(records []runtime.Record, explicitKeepFrom string, effWindow int, allowFullWindow bool) (string, []runtime.Record) {
	keepFrom := e.selectCompactTail(records, explicitKeepFrom, effWindow)
	prefix := compactPrefixRecords(records, keepFrom)
	if (keepFrom == "" || len(prefix) == 0) && explicitKeepFrom != "" {
		keepFrom = e.selectCompactTail(records, "", effWindow)
		prefix = compactPrefixRecords(records, keepFrom)
	}
	if (keepFrom == "" || len(prefix) == 0) && allowFullWindow {
		return "", store.ActiveWindowRecords(records)
	}
	if keepFrom == "" || len(prefix) == 0 {
		return "", nil
	}
	return keepFrom, prefix
}

func (e *CompactionEngine) tryAdoptAsyncAtWatermark(ctx context.Context, req *CompactRequest, effWindow int) ([]runtime.Record, bool, *runtime.Usage, error) {
	if !e.async.hasStaged(req.SessionID) {
		return req.Records, false, nil, nil
	}
	adopted, u, err := e.FlushStaged(ctx, *req)
	if err != nil {
		return req.Records, true, u, err
	}
	if len(adopted) <= len(req.Records) {
		return req.Records, false, u, nil
	}
	req.Records = adopted
	req.LastUsage = runtime.Usage{}

	_, prefix := e.resolveSyncSplit(req.Records, req.KeepFrom, effWindow, false)
	if len(prefix) == 0 {
		return adopted, true, u, nil
	}
	cState, err := e.buildCompactState(ctx, *req, prefix, true)
	if err != nil {
		return adopted, true, u, err
	}
	ok, _ := e.trigger.ShouldCompact(ctx, cState)
	return adopted, !ok, u, nil
}

func (e *CompactionEngine) SetAsync(enabled bool) {
	if e != nil {
		e.asyncEnabled.Store(enabled)
	}
}

func (e *CompactionEngine) CancelAsync(sessionID string) {
	if e != nil {
		e.async.invalidate(sessionID)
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

func (e *CompactionEngine) effectiveAsyncTrigger() Trigger {
	if e == nil {
		return nil
	}
	if e.asyncTrigger != nil {
		return e.asyncTrigger
	}
	return e.trigger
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
		Model:                 req.Model,
		ModelClient:           req.ModelClient,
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
	deferFailedEnd bool,
) ([]runtime.Record, string, *runtime.Usage, error) {
	runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactStart, SessionID: req.SessionID, Step: req.Step, Status: reason})
	out, cerr := e.compactor.Compact(ctx, cState)
	if cerr != nil {
		kind, retryable := runtime.ClassifyError(cerr)
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventError, SessionID: req.SessionID, Step: req.Step, Error: "compact failed: " + cerr.Error(), ErrorKind: kind, Retryable: retryable})
		if !deferFailedEnd {
			runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: req.SessionID, Step: req.Step, Status: "failed"})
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
	records, err := store.AppendRecord(ctx, req.Store, req.SessionID, req.Records, rec)

	endStatus := "compacted"
	var compactInfo *runtime.CompactInfo
	if err != nil {
		endStatus = "failed"
	} else {
		e.async.invalidate(req.SessionID)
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

func lastCompactRecordID(records []runtime.Record) string {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == runtime.RecordCompact {
			return records[i].ID
		}
	}
	return ""
}

func recordIndexByID(records []runtime.Record, id string) int {
	if id == "" {
		return -1
	}
	for i, r := range records {
		if r.ID == id {
			return i
		}
	}
	return -1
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
