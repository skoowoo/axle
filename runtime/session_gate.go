package runtime

import (
	"context"
	"sync"
)

// sessionGate owns the per-session lock table used to serialize timeline
// mutations within one Agent.
type sessionGate struct {
	locks sessionLockTable
}

// lock acquires the per-session lock. Background compactors use this through
// SessionCompactRequest.AcquireLock so they can serialize with foreground runs
// without cancelling themselves.
func (g *sessionGate) lock(ctx context.Context, sessionID string) (func(), error) {
	return g.locks.acquire(ctx, sessionID)
}

// asyncCompactor returns the SessionEngine's optional background pre-compaction
// capability. SessionEngine is the single source of truth for this probe.
func (a *Agent) asyncCompactor() AsyncCompactor {
	if a == nil {
		return nil
	}
	ac, _ := a.sessionEngine.(AsyncCompactor)
	return ac
}

func (a *Agent) cancelAsyncCompact(sessionID string) {
	if sessionID == "" {
		return
	}
	if ac := a.asyncCompactor(); ac != nil {
		ac.CancelAsync(sessionID)
	}
}

// enterSession cancels any in-flight background pre-compaction for sessionID
// and acquires the per-session lock.
func (a *Agent) enterSession(ctx context.Context, sessionID string) (func(), error) {
	a.cancelAsyncCompact(sessionID)
	return a.gate.lock(ctx, sessionID)
}

// admitSession opens or creates requestedID on store, serializes access for
// non-ephemeral sessions, and loads the active log together with any unresolved
// SuspendCheckpoint.
func (a *Agent) admitSession(
	ctx context.Context,
	store SessionStore,
	requestedID string,
	meta SessionMeta,
	ephemeral bool,
) (sessionID string, records []Record, cp *SuspendCheckpoint, release func(), err error) {
	release = func() {}
	if !ephemeral && requestedID != "" {
		release, err = a.enterSession(ctx, requestedID)
		if err != nil {
			return "", nil, nil, nil, err
		}
	}
	sessionID, err = store.OpenOrCreate(ctx, requestedID, meta)
	if err != nil {
		release()
		return "", nil, nil, nil, err
	}
	if !ephemeral && sessionID != "" && sessionID != requestedID {
		release()
		release, err = a.enterSession(ctx, sessionID)
		if err != nil {
			return "", nil, nil, nil, err
		}
	}
	records, cp, err = loadCheckpoint(ctx, store, sessionID)
	if err != nil {
		release()
		return "", nil, nil, nil, err
	}
	return sessionID, records, cp, release, nil
}

// admitExistingSession cancels async compaction, acquires the per-session lock,
// and loads sessionID's active log and unresolved SuspendCheckpoint.
func (a *Agent) admitExistingSession(
	ctx context.Context,
	store SessionStore,
	sessionID string,
) (records []Record, cp *SuspendCheckpoint, release func(), err error) {
	release, err = a.enterSession(ctx, sessionID)
	if err != nil {
		return nil, nil, nil, err
	}
	records, cp, err = loadCheckpoint(ctx, store, sessionID)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	return records, cp, release, nil
}

type sessionLock struct {
	ch   chan struct{}
	refs int
}

// sessionLockTable is a ref-counted, context-cancellable mutex per session ID.
type sessionLockTable struct {
	mu    sync.Mutex
	locks map[string]*sessionLock
}

func (t *sessionLockTable) acquire(ctx context.Context, sessionID string) (func(), error) {
	if sessionID == "" {
		return func() {}, nil
	}
	t.mu.Lock()
	if t.locks == nil {
		t.locks = map[string]*sessionLock{}
	}
	lk := t.locks[sessionID]
	if lk == nil {
		lk = &sessionLock{ch: make(chan struct{}, 1)}
		t.locks[sessionID] = lk
	}
	lk.refs++
	t.mu.Unlock()

	releaseRef := func() {
		t.mu.Lock()
		lk.refs--
		if lk.refs == 0 && t.locks[sessionID] == lk {
			delete(t.locks, sessionID)
		}
		t.mu.Unlock()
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
