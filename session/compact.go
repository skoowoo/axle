package session

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
)

// CompactOptions configures session.Compact.
//
// Provide Agent to coordinate safely with a live runtime.Agent (cancelling
// background async compaction, acquiring the per-session lock, and reusing
// live SystemPrompt/Tools/Stream for cache-warm compaction), or provide Store
// + Provider/Stream (+ optional Engine) for standalone offline compaction.
type CompactOptions struct {
	Store         runtime.SessionStore
	Engine        runtime.SessionEngine
	Agent         *runtime.Agent
	SessionID     string
	Provider      runtime.LLMProvider
	Stream        runtime.StreamFunc
	Model         string
	ContextWindow int
	MaxTokens     int
	Emit          func(runtime.Event)
}

// Compact manually triggers rolling compaction on opts.SessionID and returns
// the resulting checkpoint summary.
func Compact(ctx context.Context, opts CompactOptions) (string, error) {
	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		return "", errors.New("session: session id is required")
	}

	st := opts.Store
	if st == nil && opts.Agent != nil {
		st = opts.Agent.SessionStore()
	}
	if st == nil {
		return "", errors.New("session: store is required")
	}

	eng := opts.Engine
	if eng == nil && opts.Agent != nil {
		eng = opts.Agent.SessionEngine()
	}
	if eng == nil {
		eng = compact.NewEngine(compact.WithCompactor(&compact.SummaryCompactor{}))
	}
	mc, ok := eng.(ManualCompactor)
	if !ok {
		return "", errors.New("session: engine does not support manual compaction")
	}

	var summary string
	run := func() error {
		records, err := st.Load(ctx, sid)
		if err != nil {
			return err
		}
		if runtime.HasActiveSuspension(records) {
			return runtime.ErrSessionSuspended
		}

		var req runtime.SessionCompactRequest
		if opts.Agent != nil {
			req, err = opts.Agent.BuildCompactRequest(ctx, sid, opts.Model, records)
			if err != nil {
				return err
			}
			if opts.Store != nil {
				req.Store = opts.Store
			}
			if opts.Stream != nil {
				req.Stream = opts.Stream
			} else if opts.Provider != nil {
				req.Stream = opts.Provider.Stream
			}
			if opts.ContextWindow > 0 {
				req.ContextWindow = opts.ContextWindow
			}
			if opts.MaxTokens > 0 {
				req.MaxTokens = opts.MaxTokens
			}
			if opts.Emit != nil {
				req.Emit = opts.Emit
			}
		} else {
			stream := opts.Stream
			if stream == nil && opts.Provider != nil {
				stream = opts.Provider.Stream
			}
			req = runtime.SessionCompactRequest{
				Store:         st,
				SessionID:     sid,
				Model:         strings.TrimSpace(opts.Model),
				ContextWindow: opts.ContextWindow,
				MaxTokens:     opts.MaxTokens,
				Records:       records,
				Stream:        stream,
				Emit:          opts.Emit,
			}
		}

		summary, err = mc.ManualCompact(ctx, req)
		return err
	}

	if opts.Agent != nil {
		if err := opts.Agent.WithSessionLock(ctx, sid, run); err != nil {
			return "", err
		}
		return summary, nil
	}
	if err := run(); err != nil {
		return "", err
	}
	return summary, nil
}
