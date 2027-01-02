package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

// ForkOptions configures session.Fork.
// Provide Service to coordinate with a live session.Service (sharing its lock,
// store, and default metadata), or Store for standalone offline forking.
type ForkOptions struct {
	Store           runtime.SessionStore
	Service         *Service
	SourceSessionID string
	AtRecordID      string
	NewSessionID    string
	Meta            runtime.SessionMeta
}

// Fork branches a new independent linear session from opts.SourceSessionID at
// opts.AtRecordID (or the latest record when empty).
func Fork(ctx context.Context, opts ForkOptions) (string, error) {
	srcID := strings.TrimSpace(opts.SourceSessionID)
	if srcID == "" {
		return "", errors.New("session: source session id is required")
	}
	st := opts.Store
	if st == nil && opts.Service != nil {
		st = opts.Service.Store()
	}
	if st == nil {
		return "", errors.New("session: store is required")
	}
	explicitMeta := opts.Meta.Cwd != "" || opts.Meta.Model != "" || len(opts.Meta.Meta) > 0
	meta := opts.Meta
	if !explicitMeta && opts.Service != nil {
		meta = opts.Service.DefaultMeta()
	}

	var newID string
	run := func() error {
		if forker, ok := st.(Forker); ok {
			var err error
			newID, err = forker.Fork(ctx, srcID, opts.AtRecordID, opts.NewSessionID)
			if err != nil {
				return err
			}
			// Native Forkers preserve source session metadata; only overlay explicit caller Meta.
			if explicitMeta {
				return applyForkMeta(ctx, st, newID, opts.Meta)
			}
			return nil
		}

		srcRecs, err := History(ctx, st, srcID)
		if err != nil {
			return err
		}
		if len(srcRecs) == 0 {
			return fmt.Errorf("session: %q not found", srcID)
		}
		if target := strings.TrimSpace(opts.NewSessionID); target != "" {
			if existing, lerr := st.Load(ctx, target); lerr == nil && len(existing) > 0 {
				return fmt.Errorf("session: target %q already exists", target)
			}
		}

		cut := len(srcRecs)
		actualAt := ""
		if strings.TrimSpace(opts.AtRecordID) != "" {
			idx, rerr := store.ResolveRecordID(srcRecs, opts.AtRecordID)
			if rerr != nil {
				return fmt.Errorf("session: %q: %w", srcID, rerr)
			}
			cut = idx + 1
			actualAt = srcRecs[idx].ID
		} else if len(srcRecs) > 0 {
			actualAt = srcRecs[len(srcRecs)-1].ID
		}

		id, err := st.OpenOrCreate(ctx, opts.NewSessionID, meta)
		if err != nil {
			return err
		}
		newRecs, _ := st.Load(ctx, id)
		newRecs, err = store.AppendRecord(ctx, st, id, newRecs, runtime.Record{
			ID:         uuid.NewString(),
			Kind:       runtime.RecordMeta,
			ForkedFrom: &runtime.ForkOrigin{SessionID: srcID, RecordID: actualAt},
			CreatedAt:  time.Now(),
		})
		if err != nil {
			return err
		}
		for _, r := range srcRecs[:cut] {
			if r.Kind == runtime.RecordMeta || r.Kind == runtime.RecordSuspend || r.Kind == runtime.RecordResume {
				continue
			}
			cp := r
			cp.Seq = 0
			newRecs, err = store.AppendRecord(ctx, st, id, newRecs, cp)
			if err != nil {
				return err
			}
		}
		newID = id
		return nil
	}

	if opts.Service != nil {
		if err := opts.Service.WithLock(ctx, srcID, run); err != nil {
			return "", err
		}
		return newID, nil
	}
	if err := run(); err != nil {
		return "", err
	}
	return newID, nil
}

func applyForkMeta(ctx context.Context, st runtime.SessionStore, sessionID string, meta runtime.SessionMeta) error {
	if meta.Cwd == "" && meta.Model == "" && len(meta.Meta) == 0 {
		return nil
	}
	m := map[string]any{}
	if meta.Cwd != "" {
		m[store.MetaKeyCwd] = meta.Cwd
	}
	if meta.Model != "" {
		m[store.MetaKeyModel] = meta.Model
	}
	for k, v := range meta.Meta {
		m[k] = v
	}
	recs, err := st.Load(ctx, sessionID)
	if err != nil {
		return err
	}
	_, err = store.AppendRecord(ctx, st, sessionID, recs, runtime.Record{
		ID:        uuid.NewString(),
		Kind:      runtime.RecordMeta,
		CreatedAt: time.Now(),
		Meta:      m,
	})
	return err
}
