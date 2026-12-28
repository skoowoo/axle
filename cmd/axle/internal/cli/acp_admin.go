package cli

import (
	"context"
	"path/filepath"
	"strings"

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
	wantCwd := cleanFilterPath(cwd)
	out := make([]acp.SessionInfo, 0, len(list))
	for _, item := range list {
		if wantCwd != "" && (item.Cwd == "" || cleanFilterPath(item.Cwd) != wantCwd) {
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

func cleanFilterPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}
