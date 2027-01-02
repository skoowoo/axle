package session

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

// CompactOptions configures session.Compact.
// Provide Service to coordinate with a live session.Service (joining any
// in-flight background compaction or triggering the unified async pipeline
// manually and awaiting completion), or provide Store + Model (+ optional
// Engine) for standalone offline compaction.
type CompactOptions struct {
	Store         runtime.SessionStore
	Engine        Engine
	Service       *Service
	SessionID     string
	ModelClient   runtime.Model
	Model         string
	ContextWindow int
	MaxTokens     int
}

// Compact manually triggers rolling compaction on opts.SessionID and returns
// the resulting checkpoint summary.
func Compact(ctx context.Context, opts CompactOptions) (string, error) {
	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		return "", errors.New("session: session id is required")
	}

	st := opts.Store
	if st == nil && opts.Service != nil {
		st = opts.Service.Store()
	}
	if st == nil {
		return "", errors.New("session: store is required")
	}

	eng := opts.Engine
	if eng == nil && opts.Service != nil {
		eng = opts.Service.Engine()
	}
	if eng == nil {
		eng = NewCompactionEngine(WithCompactor(&SummaryCompactor{}))
	}
	mc, ok := eng.(ManualCompactor)
	if !ok {
		return "", errors.New("session: engine does not support manual compaction")
	}

	var req CompactRequest
	snapshot := func() error {
		records, err := st.Load(ctx, sid)
		if err != nil {
			return err
		}
		if store.HasActiveSuspension(records) {
			return runtime.ErrSessionSuspended
		}

		req = CompactRequest{
			Store:         st,
			SessionID:     sid,
			Model:         strings.TrimSpace(opts.Model),
			ModelClient:   opts.ModelClient,
			ContextWindow: opts.ContextWindow,
			MaxTokens:     opts.MaxTokens,
			Records:       records,
		}
		if opts.Service != nil {
			if req.Model == "" {
				req.Model = opts.Service.defaultModel
			}
			if req.ModelClient == nil {
				req.ModelClient = opts.Service.model
			}
			if req.ContextWindow <= 0 {
				req.ContextWindow = opts.Service.getContextWindow()
			}
			if req.MaxTokens <= 0 {
				req.MaxTokens = opts.Service.maxTokens
			}
			sameModel := req.Model == opts.Service.defaultModel
			req.SameModel = sameModel
			if sameModel {
				pref := opts.Service.getPrefix(sid)
				req.System = pref.system
				req.Tools = pref.tools
			}
			req.AcquireLock = opts.Service.locks.acquire
			req.TryAcquireLock = opts.Service.locks.tryAcquire
		}
		return nil
	}

	if opts.Service != nil {
		if err := opts.Service.WithLock(ctx, sid, snapshot); err != nil {
			return "", err
		}
	} else if err := snapshot(); err != nil {
		return "", err
	}

	// Execute LLM summarization and event emission outside the per-session lock;
	// CompactionEngine re-acquires AcquireLock briefly for optimistic tail CAS + append.
	return mc.ManualCompact(ctx, req)
}
