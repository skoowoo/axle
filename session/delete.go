package session

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// DeleteOptions configures session.Delete.
type DeleteOptions struct {
	Store     runtime.SessionStore
	Service   *Service
	SessionID string
}

// Delete removes opts.SessionID and any associated archives from the session store.
func Delete(ctx context.Context, opts DeleteOptions) error {
	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		return errors.New("session: session id is required")
	}
	st := opts.Store
	if st == nil && opts.Service != nil {
		st = opts.Service.Store()
	}
	if st == nil {
		return errors.New("session: store is required")
	}
	del, ok := st.(Deleter)
	if !ok {
		return errors.New("session: store does not support delete")
	}
	run := func() error {
		if opts.Service != nil {
			opts.Service.cancelAsync(sid)
		}
		if err := del.Delete(sid); err != nil {
			return err
		}
		if opts.Service != nil {
			opts.Service.clearPrefix(sid)
		}
		return nil
	}
	if opts.Service != nil {
		return opts.Service.WithLock(ctx, sid, run)
	}
	return run()
}
