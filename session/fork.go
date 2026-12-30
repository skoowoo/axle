package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

// ForkOptions configures session.Fork.
//
// Provide Store for standalone offline forking, or Agent to coordinate safely
// with a live runtime.Agent (cancelling background async compaction, acquiring
// the per-session execution lock, and inheriting Store and SessionMeta).
type ForkOptions struct {
	Store           runtime.SessionStore
	Agent           *runtime.Agent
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
	if st == nil && opts.Agent != nil {
		st = opts.Agent.SessionStore()
	}
	if st == nil {
		return "", errors.New("session: store is required")
	}
	meta := opts.Meta
	if opts.Agent != nil && meta.Cwd == "" && meta.Model == "" && len(meta.Meta) == 0 {
		meta = opts.Agent.SessionMeta()
	}

	var newID string
	run := func() error {
		if forker, ok := st.(Forker); ok {
			var err error
			newID, err = forker.Fork(ctx, srcID, opts.AtRecordID, opts.NewSessionID)
			if err != nil {
				return err
			}
			return applyForkMeta(ctx, st, newID, meta)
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
			idx, rerr := runtime.ResolveRecordID(srcRecs, opts.AtRecordID)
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
		newRecs, err = runtime.AppendRecord(ctx, st, id, newRecs, runtime.Record{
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
			newRecs, err = runtime.AppendRecord(ctx, st, id, newRecs, cp)
			if err != nil {
				return err
			}
		}
		newID = id
		return nil
	}

	if opts.Agent != nil {
		if err := opts.Agent.WithSessionLock(ctx, srcID, run); err != nil {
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
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	if meta.Cwd == "" && meta.Model == "" && len(meta.Meta) == 0 {
		return nil
	}
	header := make(map[string]any, len(meta.Meta)+2)
	for k, v := range meta.Meta {
		header[k] = v
	}
	if meta.Cwd != "" {
		header["cwd"] = meta.Cwd
	}
	if meta.Model != "" {
		header["model"] = meta.Model
	}
	recs, err := st.Load(ctx, sessionID)
	if err != nil {
		return err
	}
	_, err = runtime.AppendRecord(ctx, st, sessionID, recs, runtime.Record{
		ID:        uuid.NewString(),
		Kind:      runtime.RecordMeta,
		CreatedAt: time.Now(),
		Meta:      header,
	})
	return err
}
