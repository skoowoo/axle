package cli

import (
	"context"

	"github.com/skoowoo/axle/cmd/axle/internal/acp"
	"github.com/skoowoo/axle/session"
)

type acpSessionAdmin struct {
	store *session.JSONLStore
}

func (a acpSessionAdmin) ListSessions(_ context.Context, cwd string) ([]acp.SessionInfo, error) {
	if a.store == nil {
		return nil, nil
	}
	list, err := a.store.List()
	if err != nil {
		return nil, err
	}
	out := make([]acp.SessionInfo, 0, len(list))
	for _, item := range list {
		if cwd != "" && item.Cwd != "" && item.Cwd != cwd {
			continue
		}
		out = append(out, acp.SessionInfo{
			SessionID: item.ID,
			Title:     item.DisplayTitle(),
			UpdatedAt: item.UpdatedAt,
			Cwd:       item.Cwd,
		})
	}
	return out, nil
}

func (a acpSessionAdmin) DeleteSession(_ context.Context, sessionID string) error {
	if a.store == nil {
		return nil
	}
	return a.store.Delete(sessionID)
}
