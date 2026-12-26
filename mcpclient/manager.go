package mcpclient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skoowoo/axle/runtime"
)

const (
	defaultConnectTimeout = 30 * time.Second
	defaultCallTimeout    = 60 * time.Second
	maxToolNameLen        = 64
	stderrTailCap         = 4096
)

type ServerConfig struct {
	Name                string            `json:"name" toml:"name"`
	Type                string            `json:"type,omitempty" toml:"type,omitempty"` // "auto" | "http" | "sse" | "stdio"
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

// ServerStatus reports the connection state and capabilities of one configured MCP server.
type ServerStatus struct {
	Name         string `json:"name"`
	Transport    string `json:"transport,omitempty"`
	Connected    bool   `json:"connected"`
	ToolCount    int    `json:"toolCount"`
	HasResources bool   `json:"hasResources,omitempty"`
	HasPrompts   bool   `json:"hasPrompts,omitempty"`
	LatencyMs    int64  `json:"latencyMs,omitempty"`
	Error        string `json:"error,omitempty"`
}

// ConnectOptions configures MCP Manager fault isolation, progress, and resource/prompt exposure.
type ConnectOptions struct {
	// ClientVersion optionally sets the MCP client version reported during initialize
	// when Connect is called with an empty version string.
	ClientVersion string
	// BestEffort isolates single-server connection failures so remaining servers still work.
	// Inspect failed servers via Manager.Statuses().
	BestEffort bool
	// DisableAutoResourceTools prevents Tools() from automatically adding mcp_list_resources /
	// mcp_read_resource when a connected server advertises resource capabilities.
	DisableAutoResourceTools bool
	// DisableAutoPromptTools prevents Tools() from automatically adding mcp_list_prompts /
	// mcp_get_prompt when a connected server advertises prompt capabilities.
	DisableAutoPromptTools bool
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
// and exposes their tools via runtime.ToolSource alongside Resources/Prompts APIs.
type Manager struct {
	mu      sync.RWMutex
	opts    ConnectOptions
	order   []string
	servers map[string]*serverEntry

	auxOnce       sync.Once
	resourceTools []runtime.Tool
	promptTools   []runtime.Tool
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

// Connect connects to configured MCP servers concurrently while preserving configuration order.
// Duplicate server names are deduplicated (last config wins) so concurrent connects never race.
// Pass ConnectOptions{BestEffort: true} to isolate single-server connection failures.
func Connect(ctx context.Context, version string, configs []ServerConfig, opts ...ConnectOptions) (*Manager, error) {
	var o ConnectOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if strings.TrimSpace(version) == "" {
		version = strings.TrimSpace(o.ClientVersion)
	}
	m := NewManager(o)
	if len(configs) == 0 {
		return m, nil
	}

	// Deduplicate by server name while preserving first-seen order (last config wins).
	dedupIdx := make(map[string]int, len(configs))
	normalized := make([]ServerConfig, 0, len(configs))
	for i, cfg := range configs {
		cfg.Name = strings.TrimSpace(cfg.Name)
		if cfg.Name == "" {
			cfg.Name = fmt.Sprintf("mcp-%d", i+1)
		}
		if idx, exists := dedupIdx[cfg.Name]; exists {
			normalized[idx] = cfg
			continue
		}
		dedupIdx[cfg.Name] = len(normalized)
		normalized = append(normalized, cfg)
		m.order = append(m.order, cfg.Name)
	}

	errs := make([]error, len(normalized))
	var wg sync.WaitGroup
	for i, cfg := range normalized {
		wg.Add(1)
		go func(idx int, c ServerConfig) {
			defer wg.Done()
			if err := m.ConnectServer(ctx, version, c); err != nil {
				errs[idx] = err
				if o.BestEffort {
					m.recordFailed(c, err)
				}
			}
		}(i, cfg)
	}
	wg.Wait()

	if !o.BestEffort {
		for i, err := range errs {
			if err != nil {
				m.Close()
				return nil, fmt.Errorf("mcp %q: %w", normalized[i].Name, err)
			}
		}
	}
	return m, nil
}

// ConnectServer connects (or reconnects) a single MCP server dynamically at runtime.
func (m *Manager) ConnectServer(ctx context.Context, version string, cfg ServerConfig) error {
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" {
		cfg.Name = "mcp"
	}
	started := time.Now()
	timeout := cfg.effectiveTimeout(defaultConnectTimeout)
	kind := strings.ToLower(strings.TrimSpace(cfg.Type))
	if kind == "" && cfg.URL != "" {
		// Default URL-based servers to auto (Streamable HTTP with Legacy SSE fallback).
		kind = "auto"
	}

	switch kind {
	case "sse":
		if cfg.URL == "" {
			return fmt.Errorf("url is required for sse server")
		}
		connCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		tr := &mcp.SSEClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: buildHTTPClient(cfg),
		}
		return m.attachClient(connCtx, m.newClient(version, cfg.Name), cfg, "sse", started, tr)

	case "auto":
		if cfg.URL == "" {
			return fmt.Errorf("url is required for auto http/sse server")
		}
		httpCtx, httpCancel := context.WithTimeout(ctx, timeout)
		httpErr := m.attachClient(httpCtx, m.newClient(version, cfg.Name), cfg, "http", started, buildStreamableTransport(cfg))
		httpCancel()
		if httpErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return httpErr
		}
		// Give the Legacy HTTP+SSE fallback a fresh timeout derived from the parent ctx.
		sseCtx, sseCancel := context.WithTimeout(ctx, timeout)
		defer sseCancel()
		sseTr := &mcp.SSEClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: buildHTTPClient(cfg),
		}
		if sseErr := m.attachClient(sseCtx, m.newClient(version, cfg.Name), cfg, "sse", started, sseTr); sseErr != nil {
			return fmt.Errorf("http: %w; sse fallback: %v", httpErr, sseErr)
		}
		return nil

	case "http":
		if cfg.URL == "" {
			return fmt.Errorf("url is required for http server")
		}
		connCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return m.attachClient(connCtx, m.newClient(version, cfg.Name), cfg, "http", started, buildStreamableTransport(cfg))

	default:
		if cfg.Command == "" {
			return fmt.Errorf("either url or command must be specified")
		}
		connCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.Command(cfg.Command, cfg.Args...)
		if len(cfg.Env) > 0 {
			cmd.Env = append([]string(nil), os.Environ()...)
			for k, v := range cfg.Env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		var stderrTail *tailBuffer
		if cfg.Stderr != nil {
			cmd.Stderr = cfg.Stderr
		} else {
			// Isolate stdio server stderr so it never corrupts TUI/ACP streams,
			// while capturing recent lines for actionable connection error diagnostics.
			stderrTail = newTailBuffer(stderrTailCap)
			cmd.Stderr = stderrTail
		}
		err := m.attachClient(connCtx, m.newClient(version, cfg.Name), cfg, "stdio", started, &mcp.CommandTransport{Command: cmd})
		if err != nil && stderrTail != nil {
			if msg := strings.TrimSpace(stderrTail.String()); msg != "" {
				return fmt.Errorf("%w (stderr: %s)", err, compactStderrSnippet(msg))
			}
		}
		return err
	}
}

// ConnectTransport attaches a pre-built MCP transport (e.g. mcp.NewInMemoryTransports)
// and exposes its tools under the given server name prefix.
func (m *Manager) ConnectTransport(ctx context.Context, version, name string, transport mcp.Transport) error {
	cfg := ServerConfig{Name: name}
	client := m.newClient(version, name)
	return m.attachClient(ctx, client, cfg, "memory", time.Now(), transport)
}

// DisconnectServer closes and removes one connected MCP server by name.
func (m *Manager) DisconnectServer(name string) {
	m.mu.Lock()
	entry, ok := m.servers[name]
	if ok {
		delete(m.servers, name)
		for i, id := range m.order {
			if id == name {
				m.order = append(m.order[:i], m.order[i+1:]...)
				break
			}
		}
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

// FailedStatuses returns statuses of servers that failed to connect under BestEffort mode.
func (m *Manager) FailedStatuses() []ServerStatus {
	all := m.Statuses()
	var failed []ServerStatus
	for _, st := range all {
		if !st.Connected {
			failed = append(failed, st)
		}
	}
	return failed
}

// ServerTools returns discovered tools for one specific connected server.
func (m *Manager) ServerTools(serverName string) []runtime.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.servers[serverName]
	if !ok || !entry.status.Connected {
		return nil
	}
	out := make([]runtime.Tool, len(entry.tools))
	copy(out, entry.tools)
	return out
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
	transport := strings.ToLower(strings.TrimSpace(cfg.Type))
	if transport == "" {
		if cfg.URL != "" {
			transport = "auto"
		} else if cfg.Command != "" {
			transport = "stdio"
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.servers[cfg.Name]; ok && existing.status.Connected {
		return
	}
	if !containsString(m.order, cfg.Name) {
		m.order = append(m.order, cfg.Name)
	}
	m.servers[cfg.Name] = &serverEntry{
		name: cfg.Name,
		cfg:  cfg,
		status: ServerStatus{
			Name:      cfg.Name,
			Transport: transport,
			Connected: false,
			Error:     err.Error(),
		},
	}
}

func (m *Manager) attachClient(ctx context.Context, client *mcp.Client, cfg ServerConfig, transportName string, started time.Time, transport mcp.Transport) error {
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return err
	}
	tools, err := discoverTools(ctx, cs, cfg, m.opts.OnProgress != nil)
	if err != nil {
		_ = cs.Close()
		return err
	}

	var hasResources, hasPrompts bool
	if init := cs.InitializeResult(); init != nil && init.Capabilities != nil {
		hasResources = init.Capabilities.Resources != nil
		hasPrompts = init.Capabilities.Prompts != nil
	}

	m.mu.Lock()
	var prevSession *mcp.ClientSession
	if prev, exists := m.servers[cfg.Name]; exists {
		prevSession = prev.session
	}
	if !containsString(m.order, cfg.Name) {
		m.order = append(m.order, cfg.Name)
	}
	m.servers[cfg.Name] = &serverEntry{
		name:    cfg.Name,
		cfg:     cfg,
		session: cs,
		tools:   tools,
		status: ServerStatus{
			Name:         cfg.Name,
			Transport:    transportName,
			Connected:    true,
			ToolCount:    len(tools),
			HasResources: hasResources,
			HasPrompts:   hasPrompts,
			LatencyMs:    time.Since(started).Milliseconds(),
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

	tools, err := discoverTools(refreshCtx, cs, cfg, m.opts.OnProgress != nil)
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

type namedSession struct {
	name    string
	session *mcp.ClientSession
	timeout time.Duration
}

func (m *Manager) connectedSessions() []namedSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []namedSession
	for _, name := range m.order {
		if entry, ok := m.servers[name]; ok && entry.status.Connected && entry.session != nil {
			out = append(out, namedSession{
				name:    name,
				session: entry.session,
				timeout: entry.cfg.effectiveTimeout(defaultCallTimeout),
			})
		}
	}
	return out
}

func (m *Manager) sessionFor(serverName string) (namedSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.servers[serverName]
	if !ok || !entry.status.Connected || entry.session == nil {
		return namedSession{}, fmt.Errorf("mcp server %q is not connected", serverName)
	}
	return namedSession{
		name:    serverName,
		session: entry.session,
		timeout: entry.cfg.effectiveTimeout(defaultCallTimeout),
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

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.max:])
		return len(p), nil
	}
	if overflow := b.buf.Len() + len(p) - b.max; overflow > 0 {
		b.buf.Next(overflow)
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func compactStderrSnippet(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < 3; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			kept = append(kept, l)
		}
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	out := strings.Join(kept, " | ")
	if len(out) > 240 {
		cut := 240
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut] + "…"
	}
	return out
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
