package runtime

import "context"

type HistoryView interface {
	Project(ctx context.Context, records []Record) ([]Message, error)
}

type HistoryViewFunc func(ctx context.Context, records []Record) ([]Message, error)

func (f HistoryViewFunc) Project(ctx context.Context, records []Record) ([]Message, error) {
	return f(ctx, records)
}

type TokenEstimator interface {
	Estimate(system SystemPrompt, messages []Message, last Usage) int
}

type TokenEstimatorFunc func(system SystemPrompt, messages []Message, last Usage) int

func (f TokenEstimatorFunc) Estimate(system SystemPrompt, messages []Message, last Usage) int {
	return f(system, messages, last)
}

type CompactState struct {
	SessionID             string
	Model                 string
	ContextWindow         int
	EstimatedTokens       int
	LastUsage             Usage
	Records               []Record
	StepsSinceLastCompact int
	Meta                  map[string]any
	// Stream routes compaction model calls through the Agent's active Provider,
	// ModelInterceptors, and RetryPolicy (populated automatically by Agent).
	Stream StreamFunc
}

type CompactTrigger interface {
	ShouldCompact(ctx context.Context, state CompactState) (bool, string)
}

type CompactTriggerFunc func(ctx context.Context, state CompactState) (bool, string)

func (f CompactTriggerFunc) ShouldCompact(ctx context.Context, state CompactState) (bool, string) {
	return f(ctx, state)
}

type CompactOutput struct {
	Summary string
	Usage   *Usage
	Meta    map[string]any
}

type Compactor interface {
	Compact(ctx context.Context, state CompactState) (CompactOutput, error)
}

type CompactorFunc func(ctx context.Context, state CompactState) (CompactOutput, error)

func (f CompactorFunc) Compact(ctx context.Context, state CompactState) (CompactOutput, error) {
	return f(ctx, state)
}

type SessionMeta struct {
	Cwd   string         `json:"cwd,omitempty"`
	Model string         `json:"model,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

type SessionStore interface {
	OpenOrCreate(ctx context.Context, sessionID string, meta SessionMeta) (string, error)
	Append(ctx context.Context, sessionID string, rec Record) error
	Load(ctx context.Context, sessionID string) ([]Record, error)
}

// BlobReader is an optional SessionStore extension for hydrating externalized
// large tool outputs or media blobs on demand (e.g. during recall_history).
type BlobReader interface {
	ReadBlob(ref string) ([]byte, error)
}

// SessionForker is an optional SessionStore extension for native session forking.
type SessionForker interface {
	Fork(ctx context.Context, sourceSessionID, atRecordID, newSessionID string) (string, error)
}
