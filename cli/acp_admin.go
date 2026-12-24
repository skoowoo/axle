package cli

import (
	"context"

	"github.com/skoowoo/axle/acp"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

type acpSessionAdmin struct {
	store *session.JSONLStore
}

func (a acpSessionAdmin) ListSessions(ctx context.Context, cwd string) ([]acp.SessionInfo, error) {
	if a.store == nil {
		return nil, nil
	}
	list, err := a.store.ListSessions()
	if err != nil {
		return nil, err
	}
	out := make([]acp.SessionInfo, 0, len(list))
	for _, item := range list {
		info := acp.SessionInfo{
			SessionID: item.ID,
			Title:     item.Preview,
			UpdatedAt: item.UpdatedAt,
			Cwd:       sessionCwd(ctx, a.store, item.ID),
		}
		if cwd != "" && info.Cwd != "" && info.Cwd != cwd {
			continue
		}
		out = append(out, info)
	}
	return out, nil
}

func (a acpSessionAdmin) DeleteSession(_ context.Context, sessionID string) error {
	if a.store == nil {
		return nil
	}
	return a.store.Delete(sessionID)
}

func sessionCwd(ctx context.Context, store *session.JSONLStore, sessionID string) string {
	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return ""
	}
	for _, rec := range records {
		if rec.Kind != runtime.RecordMeta || rec.Meta == nil {
			continue
		}
		if cwd, ok := rec.Meta["cwd"].(string); ok {
			return cwd
		}
	}
	return ""
}
