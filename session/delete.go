package session

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// DeleteOptions configures session.Delete.
//
// Provide Store for standalone offline deletion, or Agent to coordinate safely
// with a live runtime.Agent (cancelling background async compaction, acquiring
// the per-session execution lock, and inheriting Agent.SessionStore when Store
// is nil).
type DeleteOptions struct {
	Store     runtime.SessionStore
	Agent     *runtime.Agent
	SessionID string
}

// Delete removes opts.SessionID and any associated archives from the session store.
// The store must implement Deleter (satisfied by store.JSONLStore and runtime.EphemeralStore).
func Delete(ctx context.Context, opts DeleteOptions) error {
	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		return errors.New("session: session id is required")
	}
	st := opts.Store
	if st == nil && opts.Agent != nil {
		st = opts.Agent.SessionStore()
	}
	if st == nil {
		return errors.New("session: store is required")
	}
	del, ok := st.(Deleter)
	if !ok {
		return errors.New("session: store does not support delete")
	}
	run := func() error {
		return del.Delete(sid)
	}
	if opts.Agent != nil {
		return opts.Agent.WithSessionLock(ctx, sid, run)
	}
	return run()
}
