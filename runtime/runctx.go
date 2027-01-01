package runtime

import (
	"context"
	"maps"
	"sync"
)

// RunInfo exposes immutable per-invocation metadata to tools, interceptors,
// approvers, prompt composers, and reminders via RunInfoFromContext.
type RunInfo struct {
	RunID     string
	SessionID string
	Meta      map[string]any
}

// RunInfoFromContext returns the active RunInfo (RunID, SessionID, Meta) for tools,
// interceptors, approvers, prompt composers, and reminders invoked during Agent.Run
// or Agent.ResumeSuspended.
func RunInfoFromContext(ctx context.Context) (RunInfo, bool) {
	st := runContextFrom(ctx)
	if st == nil {
		return RunInfo{}, false
	}
	var metaCopy map[string]any
	if len(st.meta) > 0 {
		metaCopy = make(map[string]any, len(st.meta))
		maps.Copy(metaCopy, st.meta)
	}
	return RunInfo{
		RunID:     st.runID,
		SessionID: st.sessionID,
		Meta:      metaCopy,
	}, true
}

// RunApproverFromContext returns the effective Approver for the active run:
// RunInput/ResumeInput override when set, otherwise the Agent default.
func RunApproverFromContext(ctx context.Context) (Approver, bool) {
	st := runContextFrom(ctx)
	if st == nil || st.approver == nil {
		return nil, false
	}
	return st.approver, true
}

// WithApprovedCall marks ctx as having already received explicit approval for
// the current tool call so delegated executors such as agsh do not re-prompt.
func WithApprovedCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvedToolCallKey{}, true)
}

// IsApprovedCall reports whether the current tool invocation was already explicitly
// approved via Agent.ResumeSuspended (used by delegated executors such as agsh to avoid re-prompting).
func IsApprovedCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(approvedToolCallKey{}).(bool)
	return v
}

type runCtxKey struct{}
type approvedToolCallKey struct{}

// runContextState is the per-invocation state carried on ctx for the duration
// of one Run or ResumeSuspended.
type runContextState struct {
	runID     string
	sessionID string
	meta      map[string]any
	sink      EventSink
	approver  Approver
	emitMu    sync.Mutex
}

func withRunContext(ctx context.Context, runID, sessionID string, sink EventSink, approver Approver, meta map[string]any) (context.Context, *runContextState) {
	if ctx == nil {
		ctx = context.Background()
	}
	var cp map[string]any
	if len(meta) > 0 {
		cp = make(map[string]any, len(meta))
		maps.Copy(cp, meta)
	}
	st := &runContextState{
		runID:     runID,
		sessionID: sessionID,
		meta:      cp,
		sink:      sink,
		approver:  approver,
	}
	return context.WithValue(ctx, runCtxKey{}, st), st
}

func runContextFrom(ctx context.Context) *runContextState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(runCtxKey{}).(*runContextState)
	return st
}

func runIDFromContext(ctx context.Context) string {
	if st := runContextFrom(ctx); st != nil {
		return st.runID
	}
	return ""
}
