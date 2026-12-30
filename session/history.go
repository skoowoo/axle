package session

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// History returns the complete chronological record timeline for sessionID
// across all retained archives and the active log.
func History(ctx context.Context, st runtime.SessionStore, sessionID string) ([]runtime.Record, error) {
	if st == nil {
		return nil, errors.New("session: store is required")
	}
	if hr, ok := st.(HistoryReader); ok {
		return hr.LoadHistory(ctx, sessionID)
	}
	return st.Load(ctx, sessionID)
}

// Exists reports whether sessionID has any persisted records in the active log
// without reading rotated archive files.
func Exists(ctx context.Context, st runtime.SessionStore, sessionID string) (bool, error) {
	if st == nil || strings.TrimSpace(sessionID) == "" {
		return false, nil
	}
	recs, err := st.Load(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return len(recs) > 0, nil
}

// HasCompactedHistory reports whether the session log has undergone compaction,
// meaning earlier turns are compacted and recall_history is useful.
func HasCompactedHistory(records []runtime.Record) bool {
	for _, r := range records {
		if r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != "" {
			return true
		}
	}
	return false
}
