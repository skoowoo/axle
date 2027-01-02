package session

import (
	"context"
	"sync"
)

type sessionLock struct {
	ch   chan struct{}
	refs int
}

// lockTable is a ref-counted, context-cancellable per-session mutex table.
type lockTable struct {
	mu    sync.Mutex
	locks map[string]*sessionLock
}

func (t *lockTable) acquire(ctx context.Context, sessionID string) (func(), error) {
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
