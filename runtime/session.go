package runtime

import (
	"context"
	"time"
)

// SteerMode controls when a mid-run message is injected into an active session.
type SteerMode string

const (
	SteerInterrupt SteerMode = "interrupt"
	SteerFollowUp  SteerMode = "follow_up"
)

type SessionMeta struct {
	Cwd   string         `json:"cwd,omitempty"`
	Model string         `json:"model,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

type RecordKind string

const (
	RecordMessage RecordKind = "message"
	RecordCompact RecordKind = "compact"
	RecordMeta    RecordKind = "meta"
	RecordSuspend RecordKind = "suspend"
	RecordResume  RecordKind = "resume"
)

// ForkOrigin identifies the parent session and record from which a forked session branched.
type ForkOrigin struct {
	SessionID string `json:"sessionId"`
	RecordID  string `json:"recordId,omitempty"`
}

// Record is one immutable entry in an append-only linear session log.
type Record struct {
	ID          string         `json:"id"`
	Seq         int64          `json:"seq,omitempty"`
	Kind        RecordKind     `json:"kind"`
	Message     *Message       `json:"message,omitempty"`
	Summary     string         `json:"summary,omitempty"`
	KeepFrom    string         `json:"keepFrom,omitempty"`
	ForkedFrom  *ForkOrigin    `json:"forkedFrom,omitempty"`
	Pending     *PendingBatch  `json:"suspend,omitempty"` // json tag preserved for on-disk log compatibility
	ResumeToken string         `json:"resumeToken,omitempty"`
	SteerMode   SteerMode      `json:"steerMode,omitempty"`
	CreatedAt   time.Time      `json:"createdAt"`
	Meta        map[string]any `json:"meta,omitempty"`
}

// SessionStore persists and loads append-only session records.
type SessionStore interface {
	OpenOrCreate(ctx context.Context, sessionID string, meta SessionMeta) (string, error)
	Append(ctx context.Context, sessionID string, rec Record) error
	Load(ctx context.Context, sessionID string) ([]Record, error)
}
