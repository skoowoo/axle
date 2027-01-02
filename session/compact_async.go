package session

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

const (
	defaultAsyncCompactTimeout     = 2 * time.Minute
	defaultAsyncCooldownTokenDelta = 0.10
	maxAsyncCooldowns              = 256
)

var errCompactConflict = errors.New("session: conversation changed during compaction")

// --- Pipeline 1: Unified Episode-Aware Async Pipeline (Auto + Manual Triggers) ---

type episodeCompactResult struct {
	keepFrom      string
	summary       string
	usage         *runtime.Usage
	meta          map[string]any
	skippedReason string
}

// runEpisodeCompact executes the single shared episode-aware compaction flow:
//
//  1. Pass 1 (optional): segment active user turns into semantic episodes on
//     the warm cache prefix and pick a deterministic KeepFrom boundary.
//  2. Pass 2: generate a rolling summary over the compacted prefix with exact
//     boundary guidance (reusing the same warm cache prefix).
func (e *CompactionEngine) runEpisodeCompact(
	ctx context.Context,
	baseState CompactState,
	records []runtime.Record,
	active []runtime.Record,
	effWindow int,
	mode episodePlanMode,
) (episodeCompactResult, error) {
	var (
		totalUsage      runtime.Usage
		keepFrom        string
		keepFromRole    runtime.Role
		keepFromPreview string
		prefix          []runtime.Record
		compactedEps    []Episode
		preservedEps    []Episode
	)

	userTurnCount := len(collectActiveUserTurns(active))
	minTurnsForSegment := 2
	if mode == episodePlanManual {
		// Manual trigger never skips, and with <=2 user turns there is only one
		// valid split point, so episode segmentation only adds value at 3+ turns.
		minTurnsForSegment = 3
	}

	if e.segmenter != nil && userTurnCount >= minTurnsForSegment {
		episodes, segUsage, segErr := e.segmenter.Segment(ctx, baseState)
		if segUsage != nil {
			totalUsage.Add(*segUsage)
		}
		if ctx.Err() != nil {
			return episodeCompactResult{usage: usagePtrOrNil(totalUsage)}, ctx.Err()
		}
		if segErr == nil && len(episodes) > 0 {
			plan := planEpisodeCompaction(records, episodes, effWindow, mode, e.tokenEstimator)
			if !plan.ShouldCompact {
				if mode == episodePlanAsync {
					return episodeCompactResult{
						usage:         usagePtrOrNil(totalUsage),
						skippedReason: plan.SkipReason,
					}, nil
				}
				// Manual trigger falls through to heuristic tail selection so an
				// explicit user compact request still completes.
			} else {
				keepFrom = plan.KeepFrom
				keepFromRole = plan.KeepFromRole
				keepFromPreview = plan.KeepFromPreview
				prefix = plan.Prefix
				compactedEps = plan.CompactedEpisodes
				preservedEps = plan.PreservedEpisodes
			}
		}
	}

	if keepFrom == "" || len(prefix) == 0 {
		keepFrom = e.selectCompactTail(records, "", effWindow)
		prefix = compactPrefixRecords(records, keepFrom)
		keepFromRole, keepFromPreview = recordRoleAndPreview(active, keepFrom, 80)
		compactedEps = nil
		preservedEps = nil
	}
	if keepFrom == "" || len(prefix) == 0 {
		return episodeCompactResult{
			usage:         usagePtrOrNil(totalUsage),
			skippedReason: "insufficient_history",
		}, nil
	}

	summaryState := baseState
	summaryState.Records = prefix
	summaryState.KeepFrom = keepFrom
	summaryState.KeepFromRole = keepFromRole
	summaryState.KeepFromPreview = keepFromPreview
	summaryState.CompactedEpisodes = compactedEps
	summaryState.PreservedEpisodes = preservedEps

	out, cerr := e.compactor.Compact(ctx, summaryState)
	if out.Usage != nil {
		totalUsage.Add(*out.Usage)
	}
	if cerr != nil {
		return episodeCompactResult{usage: usagePtrOrNil(totalUsage)}, cerr
	}
	if strings.TrimSpace(out.Summary) == "" {
		return episodeCompactResult{
			usage:         usagePtrOrNil(totalUsage),
			skippedReason: "empty_summary",
		}, nil
	}

	meta := mergeEpisodeMeta(out.Meta, compactedEps, preservedEps)
	return episodeCompactResult{
		keepFrom: keepFrom,
		summary:  out.Summary,
		usage:    usagePtrOrNil(totalUsage),
		meta:     meta,
	}, nil
}

func mergeEpisodeMeta(base map[string]any, compacted, preserved []Episode) map[string]any {
	if len(compacted) == 0 && len(preserved) == 0 {
		return base
	}
	out := make(map[string]any, len(base)+3)
	maps.Copy(out, base)
	out["strategy"] = "episode"
	if len(compacted) > 0 {
		out["compactedEpisodes"] = compacted
	}
	if len(preserved) > 0 {
		out["preservedEpisodes"] = preserved
	}
	return out
}

// stagedCompact holds a completed background compaction ready to be committed
// once the session lock is idle or the active turn ends/reaches the sync watermark.
type stagedCompact struct {
	recordID      string
	baseCompactID string
	keepFrom      string
	summary       string
	beforeTokens  int
	usage         *runtime.Usage
	meta          map[string]any
	status        string
	sink          runtime.EventSink
	createdAt     time.Time
}

type asyncCooldown struct {
	lastCompactID   string
	userTurns       int
	estimatedTokens int
	effectiveWindow int
}

// ManualCompact triggers the unified async compaction pipeline manually
// (bypassing threshold/cooldown) and waits for completion. If a background
// compaction is already staged or in-flight for req.SessionID, ManualCompact
// reuses and awaits it instead of cancelling and repeating work.
func (e *CompactionEngine) ManualCompact(ctx context.Context, req CompactRequest) (string, error) {
	if e.compactor == nil {
		return "", errors.New("session: compactor is not configured")
	}
	if req.Store == nil || req.SessionID == "" {
		return "", errors.New("session: store and session id are required")
	}

	// 1. Reuse any already-staged background compaction in 0ms.
	if sum, ok, err := e.flushStagedWithLock(ctx, req); err != nil || ok {
		return sum, err
	}

	// 2. Join any already in-flight background compaction instead of cancelling it.
	if job := e.async.inFlightJob(req.SessionID); job != nil {
		if sum, ok, err := e.awaitExistingJob(ctx, &req, job); err != nil || ok {
			return sum, err
		}
	}

	// 3. Trigger the exact same async worker in manual mode (ignore threshold/cooldown)
	// and wait for completion.
	if store.HasActiveSuspension(req.Records) {
		return "", runtime.ErrSessionSuspended
	}
	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)
	if fallbackKeep := e.selectCompactTail(req.Records, "", effWindow); fallbackKeep == "" || len(compactPrefixRecords(req.Records, fallbackKeep)) == 0 {
		return "", errors.New("session: not enough conversation history to compact")
	}

	active := store.ActiveWindowRecords(req.Records)
	cState, err := e.buildCompactState(ctx, req, active, req.SameModel)
	if err != nil {
		return "", err
	}

	job := e.launchAsyncJob(ctx, req, active, cState, effWindow, true)
	if job == nil {
		// Another worker raced in between steps 2 and 3; reuse or wait once.
		if sum, ok, ferr := e.flushStagedWithLock(ctx, req); ferr != nil || ok {
			return sum, ferr
		}
		if existing := e.async.inFlightJob(req.SessionID); existing != nil {
			if sum, ok, aerr := e.awaitExistingJob(ctx, &req, existing); aerr != nil || ok {
				return sum, aerr
			}
		}
		return "", errors.New("session: compaction engine is closed")
	}

	select {
	case <-job.done:
	case <-ctx.Done():
		return "", ctx.Err()
	}

	if job.err != nil {
		return "", job.err
	}
	if job.committed {
		return job.summary, nil
	}
	if job.skipped == "insufficient_history" {
		return "", errors.New("session: not enough conversation history to compact")
	}
	if job.skipped == "empty_summary" {
		return "", errors.New("session: compactor returned empty summary")
	}
	return "", errCompactConflict
}

func (e *CompactionEngine) awaitExistingJob(ctx context.Context, req *CompactRequest, job *asyncJob) (string, bool, error) {
	select {
	case <-job.done:
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
	if job.committed && strings.TrimSpace(job.summary) != "" {
		return job.summary, true, nil
	}
	if sum, ok, err := e.flushStagedWithLock(ctx, *req); err != nil || ok {
		return sum, ok, err
	}
	// Reload fresh records under lock: if a concurrent chat turn already flushed
	// this job's staged record while we waited, treat it as committed.
	if fresh, lerr := e.loadSnapshotLocked(ctx, *req); lerr == nil && len(fresh) > 0 {
		if job.recordID != "" && recordIndexByID(fresh, job.recordID) >= 0 && strings.TrimSpace(job.summary) != "" {
			return job.summary, true, nil
		}
		req.Records = fresh
	}
	return "", false, nil
}

// ScheduleAsync is the automatic threshold trigger for the unified episode-aware
// background compaction pipeline. It runs lock-free in parallel with active Chat
// turns and commits immediately when idle or via FlushStaged when the turn ends.
func (e *CompactionEngine) ScheduleAsync(ctx context.Context, req CompactRequest) {
	trig := e.effectiveAsyncTrigger()
	if !e.getAsync() || e.compactor == nil || trig == nil || req.Store == nil || req.SessionID == "" || len(req.Records) == 0 {
		return
	}
	if store.HasActiveSuspension(req.Records) {
		return
	}
	if e.async.isBusyOrStaged(req.SessionID) {
		return
	}

	active := store.ActiveWindowRecords(req.Records)
	effWindow := effectiveContextWindow(req.ContextWindow, req.MaxTokens)
	if keepFrom := e.selectCompactTail(req.Records, "", effWindow); keepFrom == "" || len(compactPrefixRecords(req.Records, keepFrom)) == 0 {
		return
	}

	cState, err := e.buildCompactState(ctx, req, active, true)
	if err != nil {
		return
	}
	baseCompactID := lastCompactRecordID(req.Records)
	userTurnCount := len(collectActiveUserTurns(active))
	if e.async.inCooldown(req.SessionID, baseCompactID, userTurnCount, cState.EstimatedTokens, effWindow) {
		return
	}

	shouldPreCompact, _ := trig.ShouldCompact(ctx, cState)
	if !shouldPreCompact {
		return
	}

	e.launchAsyncJob(ctx, req, active, cState, effWindow, false)
}

type asyncJobSpec struct {
	store          runtime.SessionStore
	sessionID      string
	step           int
	sysPrompt      runtime.SystemPrompt
	baseCompactID  string
	userTurnCount  int
	beforeTokens   int
	effWindow      int
	manual         bool
	sink           runtime.EventSink
	acquireLock    func(ctx context.Context, sessionID string) (func(), error)
	tryAcquireLock func(sessionID string) (func(), bool)
}

func (e *CompactionEngine) launchAsyncJob(
	ctx context.Context,
	req CompactRequest,
	active []runtime.Record,
	cState CompactState,
	effWindow int,
	manual bool,
) *asyncJob {
	recordsCopy := make([]runtime.Record, len(req.Records))
	copy(recordsCopy, req.Records)
	activeCopy := make([]runtime.Record, len(active))
	copy(activeCopy, active)
	cState.Records = activeCopy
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

	spec := asyncJobSpec{
		store:          req.Store,
		sessionID:      req.SessionID,
		step:           req.Step,
		sysPrompt:      req.System,
		baseCompactID:  lastCompactRecordID(recordsCopy),
		userTurnCount:  len(collectActiveUserTurns(activeCopy)),
		beforeTokens:   cState.EstimatedTokens,
		effWindow:      effWindow,
		manual:         manual,
		sink:           runtime.EventSinkFromContext(ctx),
		acquireLock:    req.AcquireLock,
		tryAcquireLock: req.TryAcquireLock,
	}

	parentCtx := context.Background()
	if manual && ctx != nil {
		parentCtx = ctx
	}

	mode := episodePlanAsync
	if manual {
		mode = episodePlanManual
	}

	return e.async.startIfIdle(spec.sessionID, parentCtx, func(bgCtx context.Context, job *asyncJob) {
		if spec.sink != nil {
			bgCtx = runtime.WithRunContext(bgCtx, runtime.RunInfo{SessionID: spec.sessionID}, spec.sink)
		}
		if spec.manual {
			runtime.Emit(bgCtx, runtime.Event{Type: runtime.EventCompactStart, SessionID: spec.sessionID, Step: spec.step, Status: "manual"})
		}

		res, cerr := e.runEpisodeCompact(bgCtx, cState, recordsCopy, activeCopy, spec.effWindow, mode)
		if cerr != nil {
			job.err = cerr
			e.emitJobFailure(bgCtx, spec, res.usage, cerr)
			return
		}
		if bgCtx.Err() != nil {
			job.err = bgCtx.Err()
			if spec.manual {
				runtime.Emit(bgCtx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: spec.sessionID, Step: spec.step, Status: "failed"})
			}
			return
		}
		if res.skippedReason != "" || res.keepFrom == "" || strings.TrimSpace(res.summary) == "" {
			job.skipped = res.skippedReason
			if !spec.manual && (res.skippedReason == "no_completed_episodes" || res.skippedReason == "insufficient_reclaim") {
				e.async.setCooldown(spec.sessionID, job.gen, asyncCooldown{
					lastCompactID:   spec.baseCompactID,
					userTurns:       spec.userTurnCount,
					estimatedTokens: spec.beforeTokens,
					effectiveWindow: spec.effWindow,
				})
			}
			if res.usage != nil && res.usage.Total() > 0 {
				u := *res.usage
				runtime.Emit(bgCtx, runtime.Event{Type: runtime.EventUsage, SessionID: spec.sessionID, Step: spec.step, Usage: &u})
			}
			if spec.manual {
				runtime.Emit(bgCtx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: spec.sessionID, Step: spec.step, Status: "skipped"})
			}
			return
		}

		staged := buildStagedCompact(spec, res)
		job.recordID = staged.recordID
		job.summary = staged.summary

		if spec.manual {
			e.commitManualJob(bgCtx, spec, job, staged)
		} else {
			e.commitOrStageAutoJob(bgCtx, spec, job, staged)
		}
	})
}

func buildStagedCompact(spec asyncJobSpec, res episodeCompactResult) stagedCompact {
	meta := map[string]any{}
	status := "manual"
	if !spec.manual {
		meta["async"] = true
		status = "async"
	}
	if len(res.meta) > 0 {
		maps.Copy(meta, res.meta)
	}
	return stagedCompact{
		recordID:      uuid.NewString(),
		baseCompactID: spec.baseCompactID,
		keepFrom:      res.keepFrom,
		summary:       res.summary,
		beforeTokens:  spec.beforeTokens,
		usage:         res.usage,
		meta:          meta,
		status:        status,
		sink:          spec.sink,
		createdAt:     time.Now(),
	}
}

func (e *CompactionEngine) emitJobFailure(ctx context.Context, spec asyncJobSpec, usage *runtime.Usage, cerr error) {
	if usage != nil && usage.Total() > 0 && (spec.manual || ctx.Err() == nil) {
		u := *usage
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventUsage, SessionID: spec.sessionID, Step: spec.step, Usage: &u})
	}
	if !spec.manual {
		return
	}
	kind, retryable := runtime.ClassifyError(cerr)
	runtime.Emit(ctx, runtime.Event{
		Type:      runtime.EventError,
		SessionID: spec.sessionID,
		Step:      spec.step,
		Error:     "compact failed: " + cerr.Error(),
		ErrorKind: kind,
		Retryable: retryable,
	})
	runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: spec.sessionID, Step: spec.step, Status: "failed"})
}

// commitManualJob commits a manually triggered compaction directly under the
// per-session lock without placing it into the shared staged slot, avoiding
// any race with concurrent turn-end FlushStaged.
func (e *CompactionEngine) commitManualJob(ctx context.Context, spec asyncJobSpec, job *asyncJob, staged stagedCompact) {
	if !e.async.isCurrentGen(spec.sessionID, job.gen) {
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: spec.sessionID, Step: spec.step, Status: "failed"})
		return
	}
	unlock := func() {}
	if spec.acquireLock != nil {
		var lerr error
		unlock, lerr = spec.acquireLock(ctx, spec.sessionID)
		if lerr != nil {
			job.err = lerr
			runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: spec.sessionID, Step: spec.step, Status: "failed"})
			return
		}
	}
	curRecords, lerr := spec.store.Load(ctx, spec.sessionID)
	if lerr != nil {
		unlock()
		job.err = lerr
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: spec.sessionID, Step: spec.step, Status: "failed"})
		return
	}
	updated, reasonErr := e.appendStagedLocked(ctx, spec.store, spec.sessionID, curRecords, staged)
	unlock()
	if reasonErr != nil {
		job.err = reasonErr
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventCompactEnd, SessionID: spec.sessionID, Step: spec.step, Status: "failed"})
		return
	}
	job.committed = true
	e.emitAsyncCommit(ctx, spec.sessionID, spec.step, spec.sysPrompt, staged, updated, false)
}

// commitOrStageAutoJob stages an automatic background compaction and commits
// immediately if the session lock is idle; if a chat turn holds the lock, it
// leaves the result staged for FlushStaged on turn end.
func (e *CompactionEngine) commitOrStageAutoJob(ctx context.Context, spec asyncJobSpec, job *asyncJob, staged stagedCompact) {
	if !e.async.stage(spec.sessionID, job.gen, staged) {
		return
	}
	var unlock func()
	switch {
	case spec.tryAcquireLock != nil:
		var ok bool
		unlock, ok = spec.tryAcquireLock(spec.sessionID)
		if !ok {
			return
		}
	case spec.acquireLock != nil:
		var lerr error
		unlock, lerr = spec.acquireLock(ctx, spec.sessionID)
		if lerr != nil {
			return
		}
	default:
		unlock = func() {}
	}

	curRecords, lerr := spec.store.Load(ctx, spec.sessionID)
	if lerr != nil {
		unlock()
		return
	}
	popped, updated, committed, _ := e.commitStagedLocked(ctx, spec.store, spec.sessionID, curRecords)
	unlock()
	if !committed {
		return
	}
	job.committed = true
	e.emitAsyncCommit(ctx, spec.sessionID, spec.step, spec.sysPrompt, popped, updated, true)
}

func (e *CompactionEngine) flushStagedWithLock(ctx context.Context, req CompactRequest) (string, bool, error) {
	return e.flushStagedViaLock(ctx, req, true)
}

func (e *CompactionEngine) loadSnapshotLocked(ctx context.Context, req CompactRequest) ([]runtime.Record, error) {
	unlock := func() {}
	if req.AcquireLock != nil {
		var err error
		unlock, err = req.AcquireLock(ctx, req.SessionID)
		if err != nil {
			return nil, err
		}
	}
	recs, err := req.Store.Load(ctx, req.SessionID)
	unlock()
	return recs, err
}

// TryFlushStaged non-blockingly acquires req.TryAcquireLock, commits any valid
// staged compaction for req.SessionID, releases the lock, and emits events.
func (e *CompactionEngine) TryFlushStaged(ctx context.Context, req CompactRequest) bool {
	_, ok, _ := e.flushStagedViaLock(ctx, req, false)
	return ok
}

func (e *CompactionEngine) flushStagedViaLock(ctx context.Context, req CompactRequest, blocking bool) (string, bool, error) {
	if e == nil || req.Store == nil || req.SessionID == "" || !e.async.hasStaged(req.SessionID) {
		return "", false, nil
	}
	unlock := func() {}
	switch {
	case blocking && req.AcquireLock != nil:
		var err error
		unlock, err = req.AcquireLock(ctx, req.SessionID)
		if err != nil {
			return "", false, err
		}
	case !blocking && req.TryAcquireLock != nil:
		var ok bool
		unlock, ok = req.TryAcquireLock(req.SessionID)
		if !ok {
			return "", false, nil
		}
	}
	curRecords, lerr := req.Store.Load(ctx, req.SessionID)
	if lerr != nil {
		unlock()
		return "", false, lerr
	}
	popped, updated, committed, _ := e.commitStagedLocked(ctx, req.Store, req.SessionID, curRecords)
	unlock()
	if !committed {
		return "", false, nil
	}
	emitCtx := ctx
	if runtime.EventSinkFromContext(emitCtx) == nil && popped.sink != nil {
		emitCtx = runtime.WithRunContext(emitCtx, runtime.RunInfo{SessionID: req.SessionID}, popped.sink)
	}
	e.emitAsyncCommit(emitCtx, req.SessionID, req.Step, req.System, popped, updated, true)
	return popped.summary, true, nil
}

// FlushStaged commits any completed background compaction staged for req.SessionID
// onto req.Records (caller must already hold the per-session lock).
func (e *CompactionEngine) FlushStaged(ctx context.Context, req CompactRequest) ([]runtime.Record, *runtime.Usage, error) {
	if e == nil || req.Store == nil || req.SessionID == "" || !e.async.hasStaged(req.SessionID) {
		return req.Records, nil, nil
	}
	popped, updated, committed, err := e.commitStagedLocked(ctx, req.Store, req.SessionID, req.Records)
	if !committed {
		// Stale/suspended staged entries are silently discarded; only surface real store errors.
		if err != nil && !errors.Is(err, runtime.ErrSessionSuspended) && !errors.Is(err, errCompactConflict) {
			return req.Records, nil, err
		}
		return req.Records, nil, nil
	}
	e.emitAsyncCommit(ctx, req.SessionID, req.Step, req.System, popped, updated, true)
	return updated, popped.usage, nil
}

func (e *CompactionEngine) commitStagedLocked(
	ctx context.Context,
	st runtime.SessionStore,
	sessionID string,
	curRecords []runtime.Record,
) (stagedCompact, []runtime.Record, bool, error) {
	staged, ok := e.async.takeStaged(sessionID)
	if !ok {
		return stagedCompact{}, curRecords, false, nil
	}
	updated, err := e.appendStagedLocked(ctx, st, sessionID, curRecords, staged)
	if err != nil {
		return stagedCompact{}, curRecords, false, err
	}
	return staged, updated, true, nil
}

func (e *CompactionEngine) appendStagedLocked(
	ctx context.Context,
	st runtime.SessionStore,
	sessionID string,
	curRecords []runtime.Record,
	staged stagedCompact,
) ([]runtime.Record, error) {
	if store.HasActiveSuspension(curRecords) {
		return curRecords, runtime.ErrSessionSuspended
	}
	if !canCommitStaged(curRecords, staged) {
		return curRecords, errCompactConflict
	}
	updated, err := store.AppendRecord(ctx, st, sessionID, curRecords, stagedRecord(staged))
	if err != nil {
		return curRecords, err
	}
	e.async.clearCooldown(sessionID)
	return updated, nil
}

// canCommitStaged verifies relaxed prefix-valid CAS invariants so a background
// compaction can safely commit after parallel chat messages were appended,
// without ever swallowing new messages or regressing a newer compaction.
func canCommitStaged(curRecords []runtime.Record, staged stagedCompact) bool {
	if staged.keepFrom == "" || strings.TrimSpace(staged.summary) == "" || len(curRecords) == 0 {
		return false
	}
	if store.HasActiveSuspension(curRecords) {
		return false
	}
	if lastCompactRecordID(curRecords) != staged.baseCompactID {
		return false
	}
	if recordIndexByID(curRecords, staged.keepFrom) < 0 {
		return false
	}
	return len(compactPrefixRecords(curRecords, staged.keepFrom)) > 0
}

func stagedRecord(staged stagedCompact) runtime.Record {
	id := staged.recordID
	if id == "" {
		id = uuid.NewString()
	}
	createdAt := staged.createdAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	return runtime.Record{
		ID:        id,
		Kind:      runtime.RecordCompact,
		Summary:   staged.summary,
		KeepFrom:  staged.keepFrom,
		CreatedAt: createdAt,
		Meta:      staged.meta,
	}
}

func (e *CompactionEngine) emitAsyncCommit(
	ctx context.Context,
	sessionID string,
	step int,
	sysPrompt runtime.SystemPrompt,
	staged stagedCompact,
	updated []runtime.Record,
	emitStart bool,
) {
	afterTokens := 0
	if afterMsgs, perr := e.historyView.Messages(ctx, updated); perr == nil {
		afterTokens = e.tokenEstimator.Estimate(sysPrompt, afterMsgs, runtime.Usage{})
	}
	if staged.usage != nil && staged.usage.Total() > 0 {
		u := *staged.usage
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventUsage, SessionID: sessionID, Step: step, Usage: &u})
	}
	if emitStart {
		status := staged.status
		if status == "" {
			status = "async"
		}
		runtime.Emit(ctx, runtime.Event{
			Type:      runtime.EventCompactStart,
			SessionID: sessionID,
			Step:      step,
			Status:    status,
		})
	}
	runtime.Emit(ctx, runtime.Event{
		Type:      runtime.EventCompactEnd,
		SessionID: sessionID,
		Step:      step,
		Status:    "compacted",
		Compact: &runtime.CompactInfo{
			BeforeTokens: staged.beforeTokens,
			AfterTokens:  afterTokens,
			KeepFrom:     staged.keepFrom,
		},
	})
}

// --- Internal Async Coordinator ---

type asyncJob struct {
	gen    uint64
	cancel context.CancelFunc
	done   chan struct{}

	// Populated exclusively by the worker goroutine before closing done.
	recordID  string
	summary   string
	committed bool
	skipped   string
	err       error
}

type asyncCoordinator struct {
	mu            sync.Mutex
	closed        bool
	nextGen       uint64
	entries       map[string]*asyncJob
	staged        map[string]stagedCompact
	cooldowns     map[string]asyncCooldown
	cooldownOrder []string
	wg            sync.WaitGroup
}

func (m *asyncCoordinator) isBusyOrStaged(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return true
	}
	if _, running := m.entries[sessionID]; running {
		return true
	}
	_, hasStaged := m.staged[sessionID]
	return hasStaged
}

func (m *asyncCoordinator) inFlightJob(sessionID string) *asyncJob {
	if sessionID == "" {
		return nil
	}
	m.mu.Lock()
	job := m.entries[sessionID]
	m.mu.Unlock()
	return job
}

func (m *asyncCoordinator) isCurrentGen(sessionID string, gen uint64) bool {
	if sessionID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	cur, ok := m.entries[sessionID]
	return ok && cur != nil && cur.gen == gen
}

func (m *asyncCoordinator) hasStaged(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	m.mu.Lock()
	_, ok := m.staged[sessionID]
	m.mu.Unlock()
	return ok
}

func (m *asyncCoordinator) stage(sessionID string, gen uint64, s stagedCompact) bool {
	if sessionID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	cur, ok := m.entries[sessionID]
	if !ok || cur == nil || cur.gen != gen {
		return false
	}
	if m.staged == nil {
		m.staged = map[string]stagedCompact{}
	}
	m.staged[sessionID] = s
	return true
}

func (m *asyncCoordinator) takeStaged(sessionID string) (stagedCompact, bool) {
	if sessionID == "" {
		return stagedCompact{}, false
	}
	m.mu.Lock()
	s, ok := m.staged[sessionID]
	if ok {
		delete(m.staged, sessionID)
	}
	m.mu.Unlock()
	return s, ok
}

func (m *asyncCoordinator) setCooldown(sessionID string, gen uint64, cd asyncCooldown) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	cur, ok := m.entries[sessionID]
	if !ok || cur == nil || cur.gen != gen {
		return
	}
	if m.cooldowns == nil {
		m.cooldowns = map[string]asyncCooldown{}
	}
	if _, exists := m.cooldowns[sessionID]; !exists {
		if len(m.cooldownOrder) >= maxAsyncCooldowns {
			evict := m.cooldownOrder[0]
			m.cooldownOrder = m.cooldownOrder[1:]
			delete(m.cooldowns, evict)
		}
		m.cooldownOrder = append(m.cooldownOrder, sessionID)
	}
	m.cooldowns[sessionID] = cd
}

func (m *asyncCoordinator) clearCooldown(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	m.deleteCooldownLocked(sessionID)
	m.mu.Unlock()
}

func (m *asyncCoordinator) deleteCooldownLocked(sessionID string) {
	if _, exists := m.cooldowns[sessionID]; !exists {
		return
	}
	delete(m.cooldowns, sessionID)
	for i, id := range m.cooldownOrder {
		if id == sessionID {
			m.cooldownOrder = append(m.cooldownOrder[:i], m.cooldownOrder[i+1:]...)
			break
		}
	}
}

func (m *asyncCoordinator) inCooldown(sessionID, lastCompactID string, userTurns, estTokens, effWindow int) bool {
	if sessionID == "" {
		return false
	}
	m.mu.Lock()
	cd, ok := m.cooldowns[sessionID]
	m.mu.Unlock()
	if !ok {
		return false
	}
	if cd.lastCompactID != lastCompactID || userTurns > cd.userTurns {
		return false
	}
	minDelta := 4000
	if effWindow > 0 {
		minDelta = max(int(float64(effWindow)*defaultAsyncCooldownTokenDelta), 500)
	}
	return estTokens < cd.estimatedTokens+minDelta
}

func (m *asyncCoordinator) waitInFlight(ctx context.Context, sessionID string) bool {
	job := m.inFlightJob(sessionID)
	if job == nil {
		return false
	}
	select {
	case <-job.done:
		return true
	case <-ctx.Done():
		return false
	}
}

// invalidate cancels any in-flight background compaction and discards any staged
// result or cooldown for sessionID (used by sync/overflow commit and session delete).
func (m *asyncCoordinator) invalidate(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	job, ok := m.entries[sessionID]
	if ok {
		delete(m.entries, sessionID)
	}
	delete(m.staged, sessionID)
	m.deleteCooldownLocked(sessionID)
	m.mu.Unlock()
	if ok && job != nil && job.cancel != nil {
		job.cancel()
	}
}

func (m *asyncCoordinator) startIfIdle(sessionID string, parentCtx context.Context, fn func(ctx context.Context, job *asyncJob)) *asyncJob {
	if sessionID == "" {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	if _, running := m.entries[sessionID]; running {
		m.mu.Unlock()
		return nil
	}
	if _, hasStaged := m.staged[sessionID]; hasStaged {
		m.mu.Unlock()
		return nil
	}
	if m.entries == nil {
		m.entries = map[string]*asyncJob{}
	}
	m.nextGen++
	gen := m.nextGen
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	bgCtx, cancel := context.WithTimeout(parentCtx, defaultAsyncCompactTimeout)
	job := &asyncJob{
		gen:    gen,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	m.entries[sessionID] = job
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer close(job.done)
		defer func() {
			cancel()
			m.mu.Lock()
			if cur, ok := m.entries[sessionID]; ok && cur.gen == gen {
				delete(m.entries, sessionID)
			}
			m.mu.Unlock()
		}()
		fn(bgCtx, job)
	}()
	return job
}

func (m *asyncCoordinator) close() {
	m.mu.Lock()
	m.closed = true
	entries := m.entries
	m.entries = nil
	m.staged = nil
	m.cooldowns = nil
	m.cooldownOrder = nil
	m.mu.Unlock()

	for _, job := range entries {
		if job != nil && job.cancel != nil {
			job.cancel()
		}
	}
	m.wg.Wait()
}
