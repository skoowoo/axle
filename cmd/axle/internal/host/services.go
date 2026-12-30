package host

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	sessionstore "github.com/skoowoo/axle/session/store"
)

// ModelCatalog is the narrow model discovery contract shared by TUI and ACP.
// *llmprovider.Router satisfies it directly.
type ModelCatalog interface {
	ListModels(ctx context.Context) ([]runtime.ModelInfo, error)
	LookupModel(ctx context.Context, modelID string) (runtime.ModelInfo, bool)
}

// MCPInspector is the narrow MCP inspection contract shared by TUI and ACP.
// *mcpclient.Manager satisfies it directly.
type MCPInspector interface {
	Statuses() []mcpclient.ServerStatus
	FailedStatuses() []mcpclient.ServerStatus
	ServerTools(name string) []runtime.Tool
}

// MCPServerInfo describes the live connection state and tools of one MCP server.
type MCPServerInfo struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport,omitempty"`
	Connected bool     `json:"connected"`
	ToolCount int      `json:"toolCount"`
	LatencyMs int64    `json:"latencyMs,omitempty"`
	Error     string   `json:"error,omitempty"`
	Tools     []string `json:"tools,omitempty"`
}

// SnapshotMCP captures live server statuses and tool names from an MCPInspector.
func SnapshotMCP(mgr MCPInspector) []MCPServerInfo {
	if mgr == nil {
		return nil
	}
	statuses := mgr.Statuses()
	out := make([]MCPServerInfo, 0, len(statuses))
	for _, st := range statuses {
		var toolNames []string
		for _, tl := range mgr.ServerTools(st.Name) {
			toolNames = append(toolNames, tl.Spec().Name)
		}
		out = append(out, MCPServerInfo{
			Name:      st.Name,
			Transport: st.Transport,
			Connected: st.Connected,
			ToolCount: st.ToolCount,
			LatencyMs: st.LatencyMs,
			Error:     st.Error,
			Tools:     toolNames,
		})
	}
	return out
}

// SessionInfo is one persisted session summary exposed to host surfaces (e.g. ACP session/list).
type SessionInfo struct {
	SessionID             string
	Cwd                   string
	Title                 string
	UpdatedAt             time.Time
	AdditionalDirectories []string
}

// SessionCatalog is the narrow session browsing/renaming contract for interactive surfaces.
type SessionCatalog interface {
	List() ([]sessionstore.SessionInfo, error)
	Rename(ctx context.Context, sessionID, title string) error
}

// SessionService unifies persisted session listing, filtering, resolution, and deletion
// across CLI, TUI, and ACP.
type SessionService struct {
	catalog sessionstore.Catalog
	store   runtime.SessionStore
}

// NewSessionService wraps a host session catalog (may be nil for ephemeral runs).
func NewSessionService(catalog sessionstore.Catalog) *SessionService {
	if catalog == nil {
		return nil
	}
	svc := &SessionService{catalog: catalog}
	if st, ok := catalog.(runtime.SessionStore); ok {
		svc.store = st
	}
	return svc
}

func (s *SessionService) List() ([]sessionstore.SessionInfo, error) {
	if s == nil || s.catalog == nil {
		return nil, nil
	}
	return s.catalog.List()
}

func (s *SessionService) Rename(ctx context.Context, sessionID, title string) error {
	if s == nil || s.catalog == nil {
		return nil
	}
	return s.catalog.Rename(ctx, sessionID, title)
}

// ListByCwd implements acp.SessionAdmin.
func (s *SessionService) ListByCwd(_ context.Context, cwd string) ([]SessionInfo, error) {
	if s == nil || s.catalog == nil {
		return nil, nil
	}
	list, err := s.catalog.List()
	if err != nil {
		return nil, err
	}
	wantCwd := CleanAbsPath(cwd)
	out := make([]SessionInfo, 0, len(list))
	for _, item := range list {
		if wantCwd != "" && (item.Cwd == "" || CleanAbsPath(item.Cwd) != wantCwd) {
			continue
		}
		out = append(out, SessionInfo{
			SessionID: item.ID,
			Title:     item.DisplayTitle(),
			UpdatedAt: item.UpdatedAt,
			Cwd:       item.Cwd,
		})
	}
	return out, nil
}

// Delete implements acp.SessionAdmin.
func (s *SessionService) Delete(_ context.Context, sessionID string) error {
	if s == nil || s.catalog == nil {
		return nil
	}
	return s.catalog.Delete(sessionID)
}

// ResolveSessionID resolves CLI session flags (--session-id / --fork / --continue).
func (s *SessionService) ResolveSessionID(ctx context.Context, sessionID, forkFrom string, continueLast bool) (string, error) {
	if s == nil || s.catalog == nil {
		return strings.TrimSpace(sessionID), nil
	}
	sessionID = strings.TrimSpace(sessionID)
	forkFrom = strings.TrimSpace(forkFrom)
	if forkFrom != "" {
		srcID, err := s.catalog.ResolveID(forkFrom)
		if err != nil {
			return "", err
		}
		if s.store == nil {
			return "", errors.New("session store is required to fork")
		}
		return session.Fork(ctx, session.ForkOptions{
			Store:           s.store,
			SourceSessionID: srcID,
			NewSessionID:    sessionID,
		})
	}
	if sessionID != "" {
		resolved, err := s.catalog.ResolveID(sessionID)
		if err == nil {
			return resolved, nil
		}
		if errors.Is(err, sessionstore.ErrSessionNotFound) {
			return sessionID, nil
		}
		return "", err
	}
	if continueLast {
		if latest, err := s.catalog.LatestID(); err == nil && latest != "" {
			return latest, nil
		}
	}
	return "", nil
}
