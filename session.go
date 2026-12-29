package axle

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
)

// Session returns a lightweight handle bound to a single conversation ID,
// unifying all session-scoped operations (Run, Resume, Steer, FollowUp,
// History, Compact, Fork, Pending, CancelPending). When id is empty, a new
// UUID session ID is generated automatically.
func (h *Harness) Session(id string) *Session {
	id = strings.TrimSpace(id)
	if id == "" {
		id = uuid.NewString()
	}
	return &Session{h: h, id: id}
}

// Session is a lightweight, goroutine-safe handle bound to a single session ID
// on a Harness. It holds no extra resources and does not need to be closed.
type Session struct {
	h  *Harness
	id string
}

// ID returns the bound session ID.
func (s *Session) ID() string {
	if s == nil {
		return ""
	}
	return s.id
}

// Run executes one agent turn on this session (always targeting s.ID()).
func (s *Session) Run(ctx context.Context, in RunInput) (*RunResult, error) {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return nil, errors.New("axle: session harness is not initialized")
	}
	in.SessionID = s.id
	return s.h.Agent.Run(ctx, in)
}

// RunText runs a single text prompt on this session.
func (s *Session) RunText(ctx context.Context, text string) (*RunResult, error) {
	return s.Run(ctx, RunInput{
		Blocks: []ContentBlock{TextBlock(text)},
	})
}

// ResumeSuspended continues this session from its persisted suspension checkpoint.
func (s *Session) ResumeSuspended(ctx context.Context, in ResumeInput) (*RunResult, error) {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return nil, errors.New("axle: session harness is not initialized")
	}
	in.SessionID = s.id
	return s.h.Agent.ResumeSuspended(ctx, in)
}

// Resume is a compatibility alias for ResumeSuspended.
func (s *Session) Resume(ctx context.Context, in ResumeInput) (*RunResult, error) {
	return s.ResumeSuspended(ctx, in)
}

// Steer redirects an active run on this session after the current tool
// completes. Returns false if no run is active.
func (s *Session) Steer(blocks ...ContentBlock) bool {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return false
	}
	return s.h.Agent.Steer(s.id, blocks...)
}

// FollowUp queues an input turn to run automatically once the current turn on
// this session finishes. Returns false if no run is active.
func (s *Session) FollowUp(blocks ...ContentBlock) bool {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return false
	}
	return s.h.Agent.FollowUp(s.id, blocks...)
}

// IsRunning reports whether this session currently has an active run.
func (s *Session) IsRunning() bool {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return false
	}
	return s.h.Agent.IsRunning(s.id)
}

// History loads the persisted record timeline for this session.
func (s *Session) History(ctx context.Context) ([]Record, error) {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return nil, errors.New("axle: session harness is not initialized")
	}
	return s.h.Agent.History(ctx, s.id)
}

// Compact manually triggers rolling compaction on this session.
func (s *Session) Compact(ctx context.Context, model string) (string, error) {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return "", errors.New("axle: session harness is not initialized")
	}
	return s.h.Agent.Compact(ctx, s.id, model)
}

// Fork branches a new independent linear session from atRecordID (or the
// latest record when empty) and returns a bound *Session handle for the fork.
func (s *Session) Fork(ctx context.Context, atRecordID, newSessionID string) (*Session, error) {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return nil, errors.New("axle: session harness is not initialized")
	}
	forkID, err := s.h.Agent.Fork(ctx, s.id, atRecordID, newSessionID)
	if err != nil {
		return nil, err
	}
	return s.h.Session(forkID), nil
}

// Pending returns the current unresolved suspension action on this session, or
// nil when the session is not suspended.
func (s *Session) Pending(ctx context.Context) (*PendingAction, error) {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return nil, errors.New("axle: session harness is not initialized")
	}
	return s.h.Agent.Pending(ctx, s.id)
}

// CancelPending aborts an unresolved suspension checkpoint on this session.
func (s *Session) CancelPending(ctx context.Context, reason string) error {
	if s == nil || s.h == nil || s.h.Agent == nil {
		return errors.New("axle: session harness is not initialized")
	}
	return s.h.Agent.CancelPending(ctx, s.id, reason)
}
