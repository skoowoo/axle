package runtime

import (
	"context"
	"encoding/json"
)

// Optional capability probes consumed by the runtime microkernel and tool
// dispatcher. Callers type-assert these; implementations may omit them.

// ReadOnlyClassifier is an optional Tool extension that classifies whether a
// specific ToolCall is side-effect-free and safe to run concurrently with other
// read-only calls (for example, a pure read-only bash command).
type ReadOnlyClassifier interface {
	IsReadOnlyCall(ctx context.Context, call ToolCall) bool
}

// ResourceInspector is an optional Tool extension that declares target paths
// touched by a specific ToolCall so permission policies enforce path rules
// without hardcoding tool names or guessing JSON schemas.
type ResourceInspector interface {
	InspectResources(input json.RawMessage) []ResourceAccess
}

// BudgetReporter is an optional LoopPolicy extension reporting declarative
// execution limits so the runtime can arm live cross-subagent token ceilings
// and expose accurate RunBudgets to notices and diagnostics.
type BudgetReporter interface {
	ReportBudget(b *RunBudgets)
}

// AsyncCompactor is an optional SessionEngine extension supporting post-run
// background pre-compaction coordinated with per-session execution locks.
// Engines with background goroutines should also implement io.Closer so
// Agent.Close cancels and drains in-flight work.
type AsyncCompactor interface {
	ScheduleAsync(ctx context.Context, req SessionCompactRequest)
	CancelAsync(sessionID string)
	SetAsync(enabled bool)
}
