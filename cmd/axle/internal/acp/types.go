package acp

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

const ProtocolVersion = 1

const (
	errCodeParse           = -32700
	errCodeMethodNotFound  = -32601
	errCodeInvalidParams   = -32602
	errCodeServer          = -32000
	errCodeSessionNotFound = -32002
)

const (
	extSteer   = "_local.axle/session/steer"
	extFollow  = "_local.axle/session/follow_up"
	extResume  = "_local.axle/session/resume"
	extPending = "_local.axle/session/pending"
	extCancel  = "_local.axle/session/cancel_pending"
	extCompact = "_local.axle/session/compact"
	extFork    = "_local.axle/session/fork"
	extSkills  = "_local.axle/session/skills"
	extMCP     = "_local.axle/session/mcp"
	extEvent   = "_local.axle/session/event"
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// MCPServerInfo describes the live connection state and tools of one MCP server in a session.
type MCPServerInfo struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport,omitempty"`
	Connected bool     `json:"connected"`
	ToolCount int      `json:"toolCount"`
	LatencyMs int64    `json:"latencyMs,omitempty"`
	Error     string   `json:"error,omitempty"`
	Tools     []string `json:"tools,omitempty"`
}

// SessionFactory creates an Agent for a session given its runtime parameters.
type SessionConfig struct {
	SessionID          string
	Cwd                string
	Model              string
	Reasoning          runtime.ReasoningEffort
	PermissionMode     permission.Mode
	Instructions       string
	ExtraWritableDirs  []string
	SkillsDirs         []string
	MCPServers         []MCPServerSpec
	ApprovalMode       string // "callback" (default) or "suspend"
	Approver           runtime.Approver
	Sink               runtime.EventSink
	RegisterMCP        func(inspector func() []MCPServerInfo)
	RegisterModeSetter func(setter func(permission.Mode) error)
}

type MCPServerSpec struct {
	Name                string            `json:"name"`
	Type                string            `json:"type,omitempty"` // "auto" | "http" | "sse" | "stdio"
	URL                 string            `json:"url,omitempty"`
	Headers             map[string]string `json:"headers,omitempty"`
	Command             string            `json:"command,omitempty"`
	Args                []string          `json:"args,omitempty"`
	AllowTools          []string          `json:"allowTools,omitempty"`
	DenyTools           []string          `json:"denyTools,omitempty"`
	EnableNotifications bool              `json:"enableNotifications,omitempty"`
	TimeoutSeconds      int               `json:"timeoutSeconds,omitempty"`
	Env                 []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"env,omitempty"`
}

func (m *MCPServerSpec) UnmarshalJSON(data []byte) error {
	var raw struct {
		Name                string          `json:"name"`
		Type                string          `json:"type,omitempty"`
		URL                 string          `json:"url,omitempty"`
		Headers             json.RawMessage `json:"headers,omitempty"`
		Command             string          `json:"command,omitempty"`
		Args                []string        `json:"args,omitempty"`
		AllowTools          []string        `json:"allowTools,omitempty"`
		DenyTools           []string        `json:"denyTools,omitempty"`
		EnableNotifications bool            `json:"enableNotifications,omitempty"`
		TimeoutSeconds      int             `json:"timeoutSeconds,omitempty"`
		Env                 []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"env,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Name = raw.Name
	m.Type = raw.Type
	m.URL = raw.URL
	m.Command = raw.Command
	m.Args = raw.Args
	m.AllowTools = raw.AllowTools
	m.DenyTools = raw.DenyTools
	m.EnableNotifications = raw.EnableNotifications
	m.TimeoutSeconds = raw.TimeoutSeconds
	m.Env = raw.Env
	m.Headers = map[string]string{}
	if len(raw.Headers) == 0 || string(raw.Headers) == "null" {
		return nil
	}
	var asMap map[string]string
	if err := json.Unmarshal(raw.Headers, &asMap); err == nil {
		m.Headers = asMap
		return nil
	}
	var asList []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw.Headers, &asList); err != nil {
		return err
	}
	for _, h := range asList {
		if h.Name != "" {
			m.Headers[h.Name] = h.Value
		}
	}
	return nil
}

type SessionFactory func(ctx context.Context, cfg SessionConfig) (*runtime.Agent, func(), error)

// SessionInfo is one entry returned by session/list.
type SessionInfo struct {
	SessionID             string
	Cwd                   string
	Title                 string
	UpdatedAt             time.Time
	AdditionalDirectories []string
}

// SessionAdmin lists and deletes persisted sessions.
type SessionAdmin interface {
	ListSessions(ctx context.Context, cwd string) ([]SessionInfo, error)
	DeleteSession(ctx context.Context, sessionID string) error
}

// ModelLister returns models that can be offered as a session config option.
type ModelLister func(ctx context.Context) ([]runtime.ModelInfo, error)

type clientCaps struct {
	compaction bool
	notices    bool
	axleEvents bool
}

type activeSession struct {
	mu           sync.Mutex
	cfg          SessionConfig
	ag           *runtime.Agent
	cleanup      func()
	mcpInspector func() []MCPServerInfo
	modeSetter   func(permission.Mode) error
	busy         bool
	closing      bool
	runSeq       uint64
	runCtx       context.Context
	cancelFn     context.CancelFunc
}
