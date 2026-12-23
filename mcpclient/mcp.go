package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/skoowoo/axle/agent"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type ServerConfig struct {
	Name    string            `json:"name"`
	Type    string            `json:"type,omitempty"` // "http" | "stdio"
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// Manager connects to configured MCP servers in-memory (no project disk files)
// and exposes their tools via agent.ToolProvider.
type Manager struct {
	mu       sync.Mutex
	sessions []*mcp.ClientSession
	tools    []agent.Tool
}

func NewManager() *Manager {
	return &Manager{}
}

func Connect(ctx context.Context, version string, configs []ServerConfig) (*Manager, error) {
	m := NewManager()
	for _, cfg := range configs {
		if err := m.connectOne(ctx, version, cfg); err != nil {
			m.Close()
			return nil, fmt.Errorf("mcp %q: %w", cfg.Name, err)
		}
	}
	return m, nil
}

// ConnectTransport attaches a pre-built MCP transport (e.g. mcp.NewInMemoryTransports)
// and exposes its tools under the given server name prefix.
func (m *Manager) ConnectTransport(ctx context.Context, version, name string, transport mcp.Transport) error {
	client := mcp.NewClient(&mcp.Implementation{Name: "axle", Version: version}, nil)
	return m.attachClient(ctx, client, name, transport)
}

func (m *Manager) connectOne(ctx context.Context, version string, cfg ServerConfig) error {
	client := mcp.NewClient(&mcp.Implementation{Name: "axle", Version: version}, nil)

	var transport mcp.Transport
	switch {
	case cfg.URL != "":
		base := http.DefaultTransport
		if tr, ok := http.DefaultTransport.(*http.Transport); ok {
			clone := tr.Clone()
			clone.ResponseHeaderTimeout = 60 * time.Second
			base = clone
		}
		httpClient := &http.Client{
			Transport: &headerTransport{base: base, headers: cfg.Headers},
		}
		transport = &mcp.StreamableClientTransport{
			Endpoint:             cfg.URL,
			HTTPClient:           httpClient,
			DisableStandaloneSSE: true,
		}
	case cfg.Command != "":
		cmd := exec.Command(cfg.Command, cfg.Args...)
		if len(cfg.Env) > 0 {
			cmd.Env = append([]string(nil), os.Environ()...)
			for k, v := range cfg.Env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		transport = &mcp.CommandTransport{Command: cmd}
	default:
		return fmt.Errorf("either url or command must be specified")
	}

	return m.attachClient(ctx, client, cfg.Name, transport)
}

func (m *Manager) attachClient(ctx context.Context, client *mcp.Client, serverName string, transport mcp.Transport) error {
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.sessions = append(m.sessions, cs)
	m.mu.Unlock()

	cursor := ""
	var discovered []agent.Tool
	for {
		res, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, t := range res.Tools {
			schemaBytes, _ := json.Marshal(t.InputSchema)
			name := t.Name
			if serverName != "" && !strings.HasPrefix(name, serverName+"__") {
				name = serverName + "__" + name
			}
			readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint
			discovered = append(discovered, &remoteTool{
				session:     cs,
				remoteName:  t.Name,
				exposedName: name,
				description: t.Description,
				schema:      schemaBytes,
				readOnly:    readOnly,
			})
		}
		if res.NextCursor == "" {
			m.mu.Lock()
			m.tools = append(m.tools, discovered...)
			m.mu.Unlock()
			return nil
		}
		cursor = res.NextCursor
	}
}

func (m *Manager) Tools(_ context.Context, _ int, _ map[string]any) ([]agent.Tool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]agent.Tool(nil), m.tools...), nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cs := range m.sessions {
		_ = cs.Close()
	}
	m.sessions = nil
	m.tools = nil
}

type remoteTool struct {
	session     *mcp.ClientSession
	remoteName  string
	exposedName string
	description string
	schema      json.RawMessage
	readOnly    bool
}

func (r *remoteTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        r.exposedName,
		Description: r.description,
		InputSchema: r.schema,
		ReadOnly:    r.readOnly,
	}
}

func (r *remoteTool) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args map[string]any
	if len(call.Input) > 0 {
		_ = json.Unmarshal(call.Input, &args)
	}
	res, err := r.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      r.remoteName,
		Arguments: args,
	})
	if err != nil {
		return agent.ToolResult{ToolCallID: call.ID, Name: r.exposedName, Content: err.Error(), IsError: true}, nil
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && tc.Text != "" {
			parts = append(parts, tc.Text)
		}
	}
	return agent.ToolResult{
		ToolCallID: call.ID,
		Name:       r.exposedName,
		Content:    strings.Join(parts, "\n"),
		IsError:    res.IsError,
	}, nil
}

type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	return h.base.RoundTrip(clone)
}
