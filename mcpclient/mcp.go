package mcpclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skoowoo/axle/runtime"
)

const (
	defaultConnectTimeout = 30 * time.Second
	defaultCallTimeout    = 60 * time.Second
)

type ServerConfig struct {
	Name                string            `json:"name" toml:"name"`
	Type                string            `json:"type,omitempty" toml:"type,omitempty"` // "http" | "sse" | "auto" | "stdio"
	URL                 string            `json:"url,omitempty" toml:"url,omitempty"`
	Headers             map[string]string `json:"headers,omitempty" toml:"headers,omitempty"`
	Command             string            `json:"command,omitempty" toml:"command,omitempty"`
	Args                []string          `json:"args,omitempty" toml:"args,omitempty"`
	Env                 map[string]string `json:"env,omitempty" toml:"env,omitempty"`
	AllowTools          []string          `json:"allowTools,omitempty" toml:"allow_tools,omitempty"`
	DenyTools           []string          `json:"denyTools,omitempty" toml:"deny_tools,omitempty"`
	EnableNotifications bool              `json:"enableNotifications,omitempty" toml:"enable_notifications,omitempty"`
	TimeoutSeconds      int               `json:"timeoutSeconds,omitempty" toml:"timeout_seconds,omitempty"`

	// Code-first Go SDK hooks (not serialized to config files).
	OAuthHandler auth.OAuthHandler          `json:"-" toml:"-"`
	HTTPClient   *http.Client               `json:"-" toml:"-"`
	ToolFilter   func(toolName string) bool `json:"-" toml:"-"`
	Stderr       io.Writer                  `json:"-" toml:"-"`
	Timeout      time.Duration              `json:"-" toml:"-"`
}

func (c ServerConfig) effectiveTimeout(fallback time.Duration) time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	if c.TimeoutSeconds > 0 {
		return time.Duration(c.TimeoutSeconds) * time.Second
	}
	return fallback
}

// ServerStatus reports the connection state of one configured MCP server.
type ServerStatus struct {
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
	ToolCount int    `json:"toolCount"`
	Error     string `json:"error,omitempty"`
}

// ResourceInfo describes a resource exposed by a connected MCP server.
type ResourceInfo struct {
	Server      string `json:"server"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ResourceContent holds the read result of an MCP resource.
type ResourceContent struct {
	Server   string                 `json:"server"`
	URI      string                 `json:"uri"`
	MIMEType string                 `json:"mimeType,omitempty"`
	Text     string                 `json:"text,omitempty"`
	Blocks   []runtime.ContentBlock `json:"blocks,omitempty"`
}

// PromptInfo describes a prompt template exposed by a connected MCP server.
type PromptInfo struct {
	Server      string           `json:"server"`
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptMessage represents one rendered message from an MCP prompt template.
type PromptMessage struct {
	Role    string                 `json:"role"`
	Content string                 `json:"content"`
	Blocks  []runtime.ContentBlock `json:"blocks,omitempty"`
}

// ConnectOptions configures MCP Manager fault isolation and progress notifications.
type ConnectOptions struct {
	// BestEffort isolates single-server connection failures so remaining servers still work.
	// Inspect failed servers via Manager.Statuses().
	BestEffort bool
	// OnProgress receives MCP notifications/progress events when servers emit progress.
	OnProgress func(serverName string, progress, total float64, message string)
}

type serverEntry struct {
	name    string
	cfg     ServerConfig
	session *mcp.ClientSession
	tools   []runtime.Tool
	status  ServerStatus
}

// Manager connects to configured MCP servers in-memory (no project disk files)
// and exposes their tools via runtime.ToolProvider alongside Resources/Prompts APIs.
type Manager struct {
	mu      sync.RWMutex
	opts    ConnectOptions
	order   []string
	servers map[string]*serverEntry
}

func NewManager(opts ...ConnectOptions) *Manager {
	var o ConnectOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return &Manager{
		opts:    o,
		servers: map[string]*serverEntry{},
	}
}

// Connect connects to configured MCP servers. Pass an optional ConnectOptions to enable
// BestEffort fault isolation or progress callbacks.
func Connect(ctx context.Context, version string, configs []ServerConfig, opts ...ConnectOptions) (*Manager, error) {
	var o ConnectOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	m := NewManager(o)
	for _, cfg := range configs {
		if err := m.ConnectServer(ctx, version, cfg); err != nil {
			if !o.BestEffort {
				m.Close()
				return nil, fmt.Errorf("mcp %q: %w", cfg.Name, err)
			}
			m.recordFailed(cfg, err)
		}
	}
	return m, nil
}

// ConnectServer connects (or reconnects) a single MCP server dynamically at runtime.
func (m *Manager) ConnectServer(ctx context.Context, version string, cfg ServerConfig) error {
	if strings.TrimSpace(cfg.Name) == "" {
		cfg.Name = "mcp"
	}
	timeout := cfg.effectiveTimeout(defaultConnectTimeout)
	connCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := m.newClient(version, cfg.Name)

	switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
	case "sse":
		if cfg.URL == "" {
			return fmt.Errorf("url is required for sse server")
		}
		tr := &mcp.SSEClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: buildHTTPClient(cfg),
		}
		return m.attachClient(connCtx, client, cfg, tr)

	case "auto":
		if cfg.URL == "" {
			return fmt.Errorf("url is required for auto http/sse server")
		}
		httpTr := buildStreamableTransport(cfg)
		err := m.attachClient(connCtx, client, cfg, httpTr)
		if err == nil {
			return nil
		}
		// Fallback to Legacy HTTP+SSE transport.
		sseClient := m.newClient(version, cfg.Name)
		sseTr := &mcp.SSEClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: buildHTTPClient(cfg),
		}
		if sseErr := m.attachClient(connCtx, sseClient, cfg, sseTr); sseErr == nil {
			return nil
		}
		return err

	default:
		var tr mcp.Transport
		switch {
		case cfg.URL != "":
			tr = buildStreamableTransport(cfg)
		case cfg.Command != "":
			cmd := exec.Command(cfg.Command, cfg.Args...)
			if len(cfg.Env) > 0 {
				cmd.Env = append([]string(nil), os.Environ()...)
				for k, v := range cfg.Env {
					cmd.Env = append(cmd.Env, k+"="+v)
				}
			}
			if cfg.Stderr != nil {
				cmd.Stderr = cfg.Stderr
			}
			tr = &mcp.CommandTransport{Command: cmd}
		default:
			return fmt.Errorf("either url or command must be specified")
		}
		return m.attachClient(connCtx, client, cfg, tr)
	}
}

// ConnectTransport attaches a pre-built MCP transport (e.g. mcp.NewInMemoryTransports)
// and exposes its tools under the given server name prefix.
func (m *Manager) ConnectTransport(ctx context.Context, version, name string, transport mcp.Transport) error {
	cfg := ServerConfig{Name: name}
	client := m.newClient(version, name)
	return m.attachClient(ctx, client, cfg, transport)
}

// DisconnectServer closes and removes one connected MCP server by name.
func (m *Manager) DisconnectServer(name string) {
	m.mu.Lock()
	entry, ok := m.servers[name]
	if ok {
		delete(m.servers, name)
	}
	m.mu.Unlock()
	if ok && entry != nil && entry.session != nil {
		_ = entry.session.Close()
	}
}

// Statuses returns connection status for every configured server (including failed ones in BestEffort mode).
func (m *Manager) Statuses() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerStatus, 0, len(m.order))
	for _, name := range m.order {
		if entry, ok := m.servers[name]; ok {
			out = append(out, entry.status)
		}
	}
	return out
}

func (m *Manager) newClient(version, serverName string) *mcp.Client {
	clientOpts := &mcp.ClientOptions{
		ToolListChangedHandler: func(ctx context.Context, _ *mcp.ToolListChangedRequest) {
			_ = m.refreshServerTools(ctx, serverName)
		},
	}
	if m.opts.OnProgress != nil {
		onProg := m.opts.OnProgress
		clientOpts.ProgressNotificationHandler = func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			if req != nil && req.Params != nil {
				onProg(serverName, req.Params.Progress, req.Params.Total, req.Params.Message)
			}
		}
	}
	return mcp.NewClient(&mcp.Implementation{Name: "axle", Version: version}, clientOpts)
}

func buildHTTPClient(cfg ServerConfig) *http.Client {
	if cfg.HTTPClient != nil {
		if len(cfg.Headers) == 0 {
			return cfg.HTTPClient
		}
		base := cfg.HTTPClient.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		clone := *cfg.HTTPClient
		clone.Transport = &headerTransport{base: base, headers: cfg.Headers}
		return &clone
	}
	base := http.DefaultTransport
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		clone := tr.Clone()
		clone.ResponseHeaderTimeout = 60 * time.Second
		base = clone
	}
	return &http.Client{
		Transport: &headerTransport{base: base, headers: cfg.Headers},
	}
}

func buildStreamableTransport(cfg ServerConfig) *mcp.StreamableClientTransport {
	return &mcp.StreamableClientTransport{
		Endpoint:             cfg.URL,
		HTTPClient:           buildHTTPClient(cfg),
		DisableStandaloneSSE: !cfg.EnableNotifications,
		OAuthHandler:         cfg.OAuthHandler,
	}
}

func (m *Manager) recordFailed(cfg ServerConfig, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.servers[cfg.Name]; !exists {
		m.order = append(m.order, cfg.Name)
	}
	m.servers[cfg.Name] = &serverEntry{
		name: cfg.Name,
		cfg:  cfg,
		status: ServerStatus{
			Name:      cfg.Name,
			Connected: false,
			Error:     err.Error(),
		},
	}
}

func (m *Manager) attachClient(ctx context.Context, client *mcp.Client, cfg ServerConfig, transport mcp.Transport) error {
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return err
	}
	tools, err := discoverTools(ctx, cs, cfg)
	if err != nil {
		_ = cs.Close()
		return err
	}

	m.mu.Lock()
	var prevSession *mcp.ClientSession
	if prev, exists := m.servers[cfg.Name]; exists {
		prevSession = prev.session
	} else {
		m.order = append(m.order, cfg.Name)
	}
	m.servers[cfg.Name] = &serverEntry{
		name:    cfg.Name,
		cfg:     cfg,
		session: cs,
		tools:   tools,
		status: ServerStatus{
			Name:      cfg.Name,
			Connected: true,
			ToolCount: len(tools),
		},
	}
	m.mu.Unlock()

	if prevSession != nil {
		_ = prevSession.Close()
	}
	return nil
}

func (m *Manager) refreshServerTools(ctx context.Context, serverName string) error {
	m.mu.RLock()
	entry, ok := m.servers[serverName]
	if !ok || entry.session == nil {
		m.mu.RUnlock()
		return nil
	}
	cs := entry.session
	cfg := entry.cfg
	m.mu.RUnlock()

	refreshCtx, cancel := context.WithTimeout(ctx, cfg.effectiveTimeout(defaultConnectTimeout))
	defer cancel()

	tools, err := discoverTools(refreshCtx, cs, cfg)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if cur, ok := m.servers[serverName]; ok && cur.session == cs {
		cur.tools = tools
		cur.status.ToolCount = len(tools)
	}
	m.mu.Unlock()
	return nil
}

func discoverTools(ctx context.Context, cs *mcp.ClientSession, cfg ServerConfig) ([]runtime.Tool, error) {
	cursor := ""
	var discovered []runtime.Tool
	callTimeout := cfg.effectiveTimeout(defaultCallTimeout)

	for {
		res, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, t := range res.Tools {
			if !toolAllowed(cfg, t.Name) {
				continue
			}
			schemaBytes, _ := json.Marshal(t.InputSchema)
			exposedName := t.Name
			if cfg.Name != "" && !strings.HasPrefix(exposedName, cfg.Name+"__") {
				exposedName = cfg.Name + "__" + exposedName
			}
			readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint
			meta := map[string]any{
				"mcp_server": cfg.Name,
				"mcp_tool":   t.Name,
			}
			if t.Annotations != nil {
				if t.Annotations.Title != "" {
					meta["title"] = t.Annotations.Title
				}
				if t.Annotations.DestructiveHint != nil {
					meta["destructiveHint"] = *t.Annotations.DestructiveHint
				}
				if t.Annotations.OpenWorldHint != nil {
					meta["openWorldHint"] = *t.Annotations.OpenWorldHint
				}
				if t.Annotations.IdempotentHint {
					meta["idempotentHint"] = true
				}
			}
			discovered = append(discovered, &remoteTool{
				session:     cs,
				remoteName:  t.Name,
				exposedName: exposedName,
				description: t.Description,
				schema:      schemaBytes,
				readOnly:    readOnly,
				meta:        meta,
				timeout:     callTimeout,
			})
		}
		if res.NextCursor == "" {
			return discovered, nil
		}
		cursor = res.NextCursor
	}
}

func toolAllowed(cfg ServerConfig, name string) bool {
	if cfg.ToolFilter != nil && !cfg.ToolFilter(name) {
		return false
	}
	if len(cfg.AllowTools) > 0 {
		matched := false
		for _, pat := range cfg.AllowTools {
			if matchToolPattern(pat, name) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pat := range cfg.DenyTools {
		if matchToolPattern(pat, name) {
			return false
		}
	}
	return true
}

func matchToolPattern(pattern, name string) bool {
	if pattern == name || pattern == "*" {
		return true
	}
	ok, _ := filepath.Match(pattern, name)
	return ok
}

// Tools implements runtime.ToolProvider.
func (m *Manager) Tools(_ context.Context, _ int, _ map[string]any) ([]runtime.Tool, error) {
	return m.AllTools(), nil
}

// AllTools returns every discovered MCP tool across connected servers.
func (m *Manager) AllTools() []runtime.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []runtime.Tool
	for _, name := range m.order {
		if entry, ok := m.servers[name]; ok && entry.status.Connected {
			all = append(all, entry.tools...)
		}
	}
	return all
}

// ListResources lists resources exposed across all connected MCP servers that support resources.
func (m *Manager) ListResources(ctx context.Context) ([]ResourceInfo, error) {
	sessions := m.connectedSessions()
	var out []ResourceInfo
	for _, pair := range sessions {
		init := pair.session.InitializeResult()
		if init != nil && init.Capabilities != nil && init.Capabilities.Resources == nil {
			continue
		}
		cursor := ""
		for {
			res, err := pair.session.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
			if err != nil {
				break
			}
			for _, r := range res.Resources {
				out = append(out, ResourceInfo{
					Server:      pair.name,
					URI:         r.URI,
					Name:        r.Name,
					Description: r.Description,
					MIMEType:    r.MIMEType,
				})
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	}
	return out, nil
}

// ReadResource reads a resource by URI from the specified MCP server.
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) (*ResourceContent, error) {
	cs, err := m.sessionFor(serverName)
	if err != nil {
		return nil, err
	}
	res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	var textParts []string
	var blocks []runtime.ContentBlock
	mime := ""
	for _, c := range res.Contents {
		if mime == "" && c.MIMEType != "" {
			mime = c.MIMEType
		}
		if c.Text != "" {
			textParts = append(textParts, c.Text)
			blocks = append(blocks, runtime.TextBlock(c.Text))
		} else if len(c.Blob) > 0 {
			if strings.HasPrefix(c.MIMEType, "image/") {
				summary := fmt.Sprintf("[resource image %s (%s), %d bytes]", c.URI, c.MIMEType, len(c.Blob))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.ImageBase64Block(c.MIMEType, base64.StdEncoding.EncodeToString(c.Blob)))
			} else {
				summary := fmt.Sprintf("[resource binary %s (%s), %d bytes]", c.URI, c.MIMEType, len(c.Blob))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.TextBlock(summary))
			}
		}
	}
	return &ResourceContent{
		Server:   serverName,
		URI:      uri,
		MIMEType: mime,
		Text:     strings.Join(textParts, "\n"),
		Blocks:   blocks,
	}, nil
}

// ListPrompts lists prompt templates exposed across all connected MCP servers that support prompts.
func (m *Manager) ListPrompts(ctx context.Context) ([]PromptInfo, error) {
	sessions := m.connectedSessions()
	var out []PromptInfo
	for _, pair := range sessions {
		init := pair.session.InitializeResult()
		if init != nil && init.Capabilities != nil && init.Capabilities.Prompts == nil {
			continue
		}
		cursor := ""
		for {
			res, err := pair.session.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: cursor})
			if err != nil {
				break
			}
			for _, p := range res.Prompts {
				var args []PromptArgument
				for _, a := range p.Arguments {
					args = append(args, PromptArgument{
						Name:        a.Name,
						Description: a.Description,
						Required:    a.Required,
					})
				}
				out = append(out, PromptInfo{
					Server:      pair.name,
					Name:        p.Name,
					Description: p.Description,
					Arguments:   args,
				})
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	}
	return out, nil
}

// GetPrompt resolves an MCP prompt template with optional arguments.
func (m *Manager) GetPrompt(ctx context.Context, serverName, name string, args map[string]string) ([]PromptMessage, error) {
	cs, err := m.sessionFor(serverName)
	if err != nil {
		return nil, err
	}
	res, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PromptMessage, 0, len(res.Messages))
	for _, msg := range res.Messages {
		text, blocks := convertMCPContent([]mcp.Content{msg.Content}, nil)
		out = append(out, PromptMessage{
			Role:    string(msg.Role),
			Content: text,
			Blocks:  blocks,
		})
	}
	return out, nil
}

// ResourceTools returns optional read-only tools (mcp_list_resources, mcp_read_resource)
// that hosts can pass to ExtraTools when they want the LLM to browse MCP resources directly.
func (m *Manager) ResourceTools() []runtime.Tool {
	type listIn struct{}
	listTool := runtime.NewFuncTool(
		"mcp_list_resources",
		"List resources exposed by connected MCP servers.",
		func(ctx context.Context, _ listIn) (string, error) {
			list, err := m.ListResources(ctx)
			if err != nil {
				return "", err
			}
			if len(list) == 0 {
				return "(no MCP resources available)", nil
			}
			b, err := json.MarshalIndent(list, "", "  ")
			return string(b), err
		},
		runtime.FuncToolReadOnly(),
	)

	readTool := &mcpReadResourceTool{mgr: m}
	return []runtime.Tool{listTool, readTool}
}

type mcpReadResourceTool struct {
	mgr *Manager
}

func (t *mcpReadResourceTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "mcp_read_resource",
		Description: "Read a resource by server name and URI from a connected MCP server.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"server": {"type": "string", "description": "MCP server name"},
				"uri": {"type": "string", "description": "Resource URI"}
			},
			"required": ["server", "uri"]
		}`),
	}
}

func (t *mcpReadResourceTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Server string `json:"server"`
		URI    string `json:"uri"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "mcp_read_resource", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	rc, err := t.mgr.ReadResource(ctx, in.Server, in.URI)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "mcp_read_resource", Content: err.Error(), IsError: true}, nil
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "mcp_read_resource",
		Content:    rc.Text,
		Blocks:     rc.Blocks,
	}, nil
}

// PromptTools returns optional read-only tools (mcp_list_prompts, mcp_get_prompt)
// that hosts can pass to ExtraTools when they want the LLM to browse MCP prompts directly.
func (m *Manager) PromptTools() []runtime.Tool {
	type listIn struct{}
	listTool := runtime.NewFuncTool(
		"mcp_list_prompts",
		"List prompt templates exposed by connected MCP servers.",
		func(ctx context.Context, _ listIn) (string, error) {
			list, err := m.ListPrompts(ctx)
			if err != nil {
				return "", err
			}
			if len(list) == 0 {
				return "(no MCP prompts available)", nil
			}
			b, err := json.MarshalIndent(list, "", "  ")
			return string(b), err
		},
		runtime.FuncToolReadOnly(),
	)

	type getIn struct {
		Server string            `json:"server" jsonschema:"MCP server name"`
		Name   string            `json:"name" jsonschema:"Prompt template name"`
		Args   map[string]string `json:"args,omitempty" jsonschema:"Optional prompt arguments"`
	}
	getTool := runtime.NewFuncTool(
		"mcp_get_prompt",
		"Retrieve and render a prompt template from a connected MCP server.",
		func(ctx context.Context, in getIn) (string, error) {
			msgs, err := m.GetPrompt(ctx, in.Server, in.Name, in.Args)
			if err != nil {
				return "", err
			}
			var sb strings.Builder
			for _, msg := range msgs {
				fmt.Fprintf(&sb, "[%s]\n%s\n\n", msg.Role, msg.Content)
			}
			return strings.TrimSpace(sb.String()), nil
		},
		runtime.FuncToolReadOnly(),
	)
	return []runtime.Tool{listTool, getTool}
}

type namedSession struct {
	name    string
	session *mcp.ClientSession
}

func (m *Manager) connectedSessions() []namedSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []namedSession
	for _, name := range m.order {
		if entry, ok := m.servers[name]; ok && entry.status.Connected && entry.session != nil {
			out = append(out, namedSession{name: name, session: entry.session})
		}
	}
	return out
}

func (m *Manager) sessionFor(serverName string) (*mcp.ClientSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.servers[serverName]
	if !ok || !entry.status.Connected || entry.session == nil {
		return nil, fmt.Errorf("mcp server %q is not connected", serverName)
	}
	return entry.session, nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	sessions := make([]*mcp.ClientSession, 0, len(m.servers))
	for _, entry := range m.servers {
		if entry.session != nil {
			sessions = append(sessions, entry.session)
		}
	}
	m.servers = map[string]*serverEntry{}
	m.order = nil
	m.mu.Unlock()

	for _, cs := range sessions {
		_ = cs.Close()
	}
}

type remoteTool struct {
	session     *mcp.ClientSession
	remoteName  string
	exposedName string
	description string
	schema      json.RawMessage
	readOnly    bool
	meta        map[string]any
	timeout     time.Duration
}

func (r *remoteTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        r.exposedName,
		Description: r.description,
		InputSchema: r.schema,
		ReadOnly:    r.readOnly,
		Meta:        r.meta,
	}
}

func (r *remoteTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var args map[string]any
	if len(call.Input) > 0 && string(call.Input) != "null" {
		if err := json.Unmarshal(call.Input, &args); err != nil {
			return runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       r.exposedName,
				Content:    "invalid arguments: " + err.Error(),
				IsError:    true,
			}, nil
		}
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if r.timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}
	res, err := r.session.CallTool(callCtx, &mcp.CallToolParams{
		Name:      r.remoteName,
		Arguments: args,
	})
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: r.exposedName, Content: err.Error(), IsError: true}, nil
	}

	text, blocks := convertMCPContent(res.Content, res.StructuredContent)
	var meta map[string]any
	if res.StructuredContent != nil {
		meta = map[string]any{"structuredContent": res.StructuredContent}
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       r.exposedName,
		Content:    text,
		Blocks:     blocks,
		IsError:    res.IsError,
		Meta:       meta,
	}, nil
}

func convertMCPContent(items []mcp.Content, structured any) (string, []runtime.ContentBlock) {
	var textParts []string
	var blocks []runtime.ContentBlock
	hasMedia := false

	for _, c := range items {
		switch v := c.(type) {
		case *mcp.TextContent:
			if v != nil && v.Text != "" {
				textParts = append(textParts, v.Text)
				blocks = append(blocks, runtime.TextBlock(v.Text))
			}
		case *mcp.ImageContent:
			if v != nil && len(v.Data) > 0 {
				hasMedia = true
				mime := v.MIMEType
				if mime == "" {
					mime = "image/png"
				}
				summary := fmt.Sprintf("[image %s, %d bytes]", mime, len(v.Data))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.ImageBase64Block(mime, base64.StdEncoding.EncodeToString(v.Data)))
			}
		case *mcp.AudioContent:
			if v != nil && len(v.Data) > 0 {
				summary := fmt.Sprintf("[audio %s, %d bytes]", v.MIMEType, len(v.Data))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.TextBlock(summary))
			}
		case *mcp.EmbeddedResource:
			if v != nil && v.Resource != nil {
				rc := v.Resource
				if rc.Text != "" {
					entry := fmt.Sprintf("[resource %s]\n%s", rc.URI, rc.Text)
					textParts = append(textParts, entry)
					blocks = append(blocks, runtime.TextBlock(entry))
				} else if len(rc.Blob) > 0 {
					if strings.HasPrefix(rc.MIMEType, "image/") {
						hasMedia = true
						summary := fmt.Sprintf("[resource image %s (%s), %d bytes]", rc.URI, rc.MIMEType, len(rc.Blob))
						textParts = append(textParts, summary)
						blocks = append(blocks, runtime.ImageBase64Block(rc.MIMEType, base64.StdEncoding.EncodeToString(rc.Blob)))
					} else {
						summary := fmt.Sprintf("[resource %s (%s), %d bytes]", rc.URI, rc.MIMEType, len(rc.Blob))
						textParts = append(textParts, summary)
						blocks = append(blocks, runtime.TextBlock(summary))
					}
				}
			}
		case *mcp.ResourceLink:
			if v != nil {
				summary := fmt.Sprintf("[resource link %s (%s)]", v.Name, v.URI)
				if v.Description != "" {
					summary += ": " + v.Description
				}
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.TextBlock(summary))
			}
		}
	}

	if len(textParts) == 0 && structured != nil {
		if b, err := json.Marshal(structured); err == nil {
			s := string(b)
			textParts = append(textParts, s)
			blocks = append(blocks, runtime.TextBlock(s))
		}
	}
	if !hasMedia {
		// Keep ToolResult compact when result is pure text.
		return strings.Join(textParts, "\n"), nil
	}
	return strings.Join(textParts, "\n"), blocks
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
