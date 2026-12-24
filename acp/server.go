package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
)

const ProtocolVersion = 1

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

// SessionFactory creates an Agent for a session given its runtime parameters.
type SessionConfig struct {
	SessionID        string
	Cwd              string
	Model            string
	Reasoning        agent.ReasoningEffort
	PermissionMode   permission.Mode
	Instructions     string
	ExtraAllowedDirs []string
	SkillsDirs       []string
	MCPServers       []MCPServerSpec
	Approver         agent.Approver
	Sink             agent.EventSink
}

type MCPServerSpec struct {
	Name    string            `json:"name"`
	Type    string            `json:"type,omitempty"` // "http" | "sse" | "stdio"
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"env,omitempty"`
}

type SessionFactory func(ctx context.Context, cfg SessionConfig) (*agent.Agent, func(), error)

type activeSession struct {
	mu       sync.Mutex
	cfg      SessionConfig
	ag       *agent.Agent
	cleanup  func()
	busy     bool
	runCtx   context.Context
	cancelFn context.CancelFunc
}

type Server struct {
	version  string
	factory  SessionFactory
	in       io.Reader
	out      io.Writer
	writeMu  sync.Mutex
	sessMu   sync.Mutex
	sessions map[string]*activeSession

	nextReqID atomic.Int64
	pendingMu sync.Mutex
	pending   map[string]chan rpcMessage
	wg        sync.WaitGroup
}

func NewServer(version string, factory SessionFactory, in io.Reader, out io.Writer) *Server {
	return &Server{
		version:  version,
		factory:  factory,
		in:       in,
		out:      out,
		sessions: map[string]*activeSession{},
		pending:  map[string]chan rpcMessage{},
	}
}

func (s *Server) Serve(ctx context.Context) error {
	defer s.closeAll()

	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		// Response to a server-initiated request (e.g. session/request_permission).
		if msg.Method == "" && len(msg.ID) > 0 {
			key := string(msg.ID)
			s.pendingMu.Lock()
			ch := s.pending[key]
			delete(s.pending, key)
			s.pendingMu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}
		if msg.Method == "session/prompt" {
			if !s.claimPrompt(ctx, msg) {
				continue
			}
			s.wg.Add(1)
			go func(m rpcMessage) {
				defer s.wg.Done()
				defer s.releasePrompt(m)
				s.handleMessage(ctx, m)
			}(msg)
		} else {
			s.handleMessage(ctx, msg)
		}
	}
	s.wg.Wait()
	return sc.Err()
}

func (s *Server) closeAll() {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for _, sess := range s.sessions {
		sess.mu.Lock()
		if sess.cancelFn != nil {
			sess.cancelFn()
		}
		sess.busy = false
		sess.runCtx = nil
		sess.cancelFn = nil
		if sess.cleanup != nil {
			sess.cleanup()
		}
		sess.mu.Unlock()
	}
}

func (s *Server) handleMessage(ctx context.Context, msg rpcMessage) {
	switch msg.Method {
	case "initialize":
		s.reply(msg.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"agentInfo": map[string]string{
				"name":    "axle",
				"version": s.version,
			},
			"agentCapabilities": map[string]any{
				"loadSession": true,
				"promptCapabilities": map[string]bool{
					"image":           true,
					"embeddedContext": true,
				},
				"mcpCapabilities": map[string]bool{
					"http": true,
					"sse":  true,
				},
			},
		}, nil)

	case "session/new":
		s.handleSessionOpen(ctx, msg, false)

	case "session/load":
		s.handleSessionOpen(ctx, msg, true)

	case "session/set_model":
		var p struct {
			SessionID string `json:"sessionId"`
			ModelID   string `json:"modelId"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
			return
		}
		sess := s.getSession(p.SessionID)
		if sess == nil {
			s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
			return
		}
		sess.mu.Lock()
		sess.cfg.Model = p.ModelID
		sess.mu.Unlock()
		s.reply(msg.ID, map[string]any{}, nil)

	case "session/set_mode":
		var p struct {
			SessionID string `json:"sessionId"`
			ModeID    string `json:"modeId"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
			return
		}
		sess := s.getSession(p.SessionID)
		if sess == nil {
			s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
			return
		}
		sess.mu.Lock()
		sess.cfg.PermissionMode = permission.Mode(p.ModeID)
		ag := sess.ag
		sess.mu.Unlock()
		if ag != nil {
			ag.SetPermissionPolicy(permission.New(permission.Mode(p.ModeID)))
		}
		s.reply(msg.ID, map[string]any{}, nil)

	case "session/prompt":
		s.handlePrompt(ctx, msg)

	case "session/cancel":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if sess := s.getSession(p.SessionID); sess != nil {
			sess.mu.Lock()
			if sess.cancelFn != nil {
				sess.cancelFn()
			}
			sess.mu.Unlock()
		}
		if len(msg.ID) > 0 {
			s.reply(msg.ID, map[string]any{}, nil)
		}

	default:
		if len(msg.ID) > 0 {
			s.reply(msg.ID, nil, &rpcError{Code: -32601, Message: "method not found: " + msg.Method})
		}
	}
}

func (s *Server) handleSessionOpen(ctx context.Context, msg rpcMessage, isLoad bool) {
	var p struct {
		SessionID  string          `json:"sessionId"`
		Cwd        string          `json:"cwd"`
		MCPServers []MCPServerSpec `json:"mcpServers"`
		Meta       struct {
			SessionID        string   `json:"sessionId"`
			Model            string   `json:"model"`
			Reasoning        string   `json:"reasoning"`
			PermissionMode   string   `json:"permissionMode"`
			Instructions     string   `json:"instructions"`
			ExtraAllowedDirs []string `json:"extraAllowedDirs"`
			SkillsDirs       []string `json:"skillsDirs"`
			Replay           *bool    `json:"replay"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sid := p.SessionID
	if sid == "" {
		sid = p.Meta.SessionID
	}
	if sid == "" {
		if isLoad {
			s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: "sessionId is required for session/load"})
			return
		}
		sid = uuid.NewString()
	}
	cwd := p.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	mode := permission.Mode(p.Meta.PermissionMode)
	if mode == "" {
		mode = permission.ModeBypass
	}

	cfg := SessionConfig{
		SessionID:        sid,
		Cwd:              cwd,
		Model:            p.Meta.Model,
		Reasoning:        agent.ReasoningEffort(p.Meta.Reasoning),
		PermissionMode:   mode,
		Instructions:     strings.TrimSpace(p.Meta.Instructions),
		ExtraAllowedDirs: p.Meta.ExtraAllowedDirs,
		SkillsDirs:       p.Meta.SkillsDirs,
		MCPServers:       p.MCPServers,
		Approver:         s.newApprover(sid),
		Sink:             s.newEventSink(sid),
	}
	ag, cleanup, err := s.factory(ctx, cfg)
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
		return
	}

	s.sessMu.Lock()
	if prev, ok := s.sessions[sid]; ok && prev.cleanup != nil {
		prev.cleanup()
	}
	s.sessions[sid] = &activeSession{cfg: cfg, ag: ag, cleanup: cleanup}
	s.sessMu.Unlock()

	if isLoad {
		replay := p.Meta.Replay == nil || *p.Meta.Replay
		if replay {
			if err := s.replaySession(ctx, ag, sid); err != nil {
				s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
				return
			}
		}
		s.reply(msg.ID, map[string]any{}, nil)
		return
	}
	s.reply(msg.ID, map[string]any{"sessionId": sid}, nil)
}

func (s *Server) handlePrompt(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
			Resource *struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Blob     string `json:"blob"`
			} `json:"resource"`
		} `json:"prompt"`
		Meta struct {
			Instructions string `json:"instructions"`
			Model        string `json:"model"`
			Reasoning    string `json:"reasoning"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session: " + p.SessionID})
		return
	}

	var blocks []agent.ContentBlock
	for _, b := range p.Prompt {
		switch b.Type {
		case "text":
			blocks = append(blocks, agent.TextBlock(b.Text))
		case "image":
			if b.Data != "" {
				blocks = append(blocks, agent.ImageBase64Block(b.MimeType, b.Data))
			}
		case "resource":
			if b.Resource != nil {
				if b.Resource.Text != "" {
					header := ""
					if b.Resource.URI != "" {
						header = "[resource " + b.Resource.URI + "]\n"
					}
					blocks = append(blocks, agent.TextBlock(header+b.Resource.Text))
				} else if b.Resource.Blob != "" && strings.HasPrefix(b.Resource.MimeType, "image/") {
					blocks = append(blocks, agent.ImageBase64Block(b.Resource.MimeType, b.Resource.Blob))
				}
			}
		}
	}

	sess.mu.Lock()
	runCtx := sess.runCtx
	if runCtx == nil {
		runCtx = ctx
	}
	model := sess.cfg.Model
	if p.Meta.Model != "" {
		model = p.Meta.Model
	}
	reasoning := sess.cfg.Reasoning
	if p.Meta.Reasoning != "" {
		reasoning = agent.ReasoningEffort(p.Meta.Reasoning)
	}
	sess.mu.Unlock()

	res, err := sess.ag.Run(runCtx, agent.RunInput{
		SessionID:    p.SessionID,
		Blocks:       blocks,
		Model:        model,
		Reasoning:    reasoning,
		Instructions: p.Meta.Instructions,
	})
	if err != nil {
		if runCtx.Err() != nil {
			s.reply(msg.ID, map[string]any{"stopReason": "cancelled"}, nil)
			return
		}
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
		return
	}
	s.reply(msg.ID, map[string]any{
		"stopReason": res.StopReason,
		"_meta": map[string]any{
			"usage":      res.TotalUsage,
			"steps":      res.Steps,
			"durationMs": res.Duration.Milliseconds(),
		},
	}, nil)
}

func (s *Server) replaySession(ctx context.Context, ag *agent.Agent, sessionID string) error {
	records, err := ag.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.Kind == agent.RecordCompact && strings.TrimSpace(rec.Summary) != "" {
			s.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "[Conversation summary]\n" + rec.Summary},
				},
			})
			continue
		}
		if rec.Kind != agent.RecordMessage || rec.Message == nil {
			continue
		}
		msg := rec.Message
		switch msg.Role {
		case agent.RoleUser:
			for _, b := range msg.Blocks {
				if b.Type == agent.BlockText && b.Text != "" {
					s.notify("session/update", map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "user_message_chunk",
							"content":       map[string]any{"type": "text", "text": b.Text},
						},
					})
				}
			}
		case agent.RoleAssistant:
			for _, b := range msg.Blocks {
				switch b.Type {
				case agent.BlockThought:
					if b.Thought != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_thought_chunk",
								"content":       map[string]any{"type": "text", "text": b.Thought},
							},
						})
					}
				case agent.BlockText:
					if b.Text != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": b.Text},
							},
						})
					}
				case agent.BlockToolCall:
					if b.ToolCall != nil {
						var rawInput any
						_ = json.Unmarshal(b.ToolCall.Input, &rawInput)
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    b.ToolCall.ID,
								"title":         b.ToolCall.Name,
								"status":        "completed",
								"rawInput":      rawInput,
							},
						})
					}
				}
			}
		case agent.RoleTool:
			for _, b := range msg.Blocks {
				if b.Type != agent.BlockToolResult || b.ToolResult == nil {
					continue
				}
				status := "completed"
				if b.ToolResult.IsError {
					status = "failed"
				}
				update := map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    b.ToolResult.ToolCallID,
					"status":        status,
					"content": []map[string]any{
						{"type": "content", "content": map[string]any{"type": "text", "text": b.ToolResult.Content}},
					},
				}
				if len(b.ToolResult.Locations) > 0 {
					update["locations"] = b.ToolResult.Locations
				}
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update":    update,
				})
			}
		}
	}
	return nil
}

func (s *Server) newEventSink(sessionID string) agent.EventSink {
	return agent.EventSinkFunc(func(ev agent.Event) {
		switch ev.Type {
		case agent.EventTextDelta:
			s.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": ev.Delta},
				},
			})
		case agent.EventThoughtDelta:
			s.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_thought_chunk",
					"content":       map[string]any{"type": "text", "text": ev.Delta},
				},
			})
		case agent.EventToolStart:
			if ev.ToolCall != nil {
				var rawInput any
				_ = json.Unmarshal(ev.ToolCall.Input, &rawInput)
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    ev.ToolCall.ID,
						"title":         ev.ToolCall.Name,
						"status":        "in_progress",
						"rawInput":      rawInput,
					},
				})
			}
		case agent.EventToolEnd:
			if ev.ToolResult != nil {
				status := "completed"
				if ev.ToolResult.IsError {
					status = "failed"
				}
				update := map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    ev.ToolResult.ToolCallID,
					"status":        status,
					"content": []map[string]any{
						{"type": "content", "content": map[string]any{"type": "text", "text": ev.ToolResult.Content}},
					},
				}
				if len(ev.ToolResult.Locations) > 0 {
					update["locations"] = ev.ToolResult.Locations
				}
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update":    update,
				})
			}
		}
	})
}

func (s *Server) newApprover(sessionID string) agent.Approver {
	return agent.ApproverFunc(func(ctx context.Context, call agent.ToolCall, reason string) (bool, error) {
		id := fmt.Sprintf(`"perm-%d"`, s.nextReqID.Add(1))
		ch := make(chan rpcMessage, 1)
		s.pendingMu.Lock()
		s.pending[id] = ch
		s.pendingMu.Unlock()
		defer func() {
			s.pendingMu.Lock()
			delete(s.pending, id)
			s.pendingMu.Unlock()
		}()

		var rawInput any
		_ = json.Unmarshal(call.Input, &rawInput)
		s.writeJSON(rpcMessage{
			JSONRPC: "2.0",
			ID:      json.RawMessage(id),
			Method:  "session/request_permission",
			Params: mustMarshal(map[string]any{
				"sessionId": sessionID,
				"toolCall": map[string]any{
					"toolCallId": call.ID,
					"title":      call.Name,
					"rawInput":   rawInput,
				},
				"options": []map[string]string{
					{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
					{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
				},
				"_meta": map[string]string{"reason": reason},
			}),
		})

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case resp := <-ch:
			if resp.Error != nil {
				return false, nil
			}
			b, _ := json.Marshal(resp.Result)
			var out struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			_ = json.Unmarshal(b, &out)
			return out.Outcome.Outcome == "selected" && strings.HasPrefix(out.Outcome.OptionID, "allow"), nil
		}
	})
}

func (s *Server) claimPrompt(ctx context.Context, msg rpcMessage) bool {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil || p.SessionID == "" {
		return true
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		return true
	}
	runCtx, cancel := context.WithCancel(ctx)
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.busy {
		cancel()
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: "session is busy"})
		return false
	}
	sess.busy = true
	sess.runCtx = runCtx
	sess.cancelFn = cancel
	return true
}

func (s *Server) releasePrompt(msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil || p.SessionID == "" {
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	if sess.cancelFn != nil {
		sess.cancelFn()
	}
	sess.busy = false
	sess.runCtx = nil
	sess.cancelFn = nil
	sess.mu.Unlock()
}

func (s *Server) getSession(id string) *activeSession {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	return s.sessions[id]
}

func (s *Server) reply(id json.RawMessage, result any, rpcErr *rpcError) {
	if len(id) == 0 {
		return
	}
	s.writeJSON(rpcMessage{JSONRPC: "2.0", ID: id, Result: result, Error: rpcErr})
}

func (s *Server) notify(method string, params any) {
	s.writeJSON(rpcMessage{JSONRPC: "2.0", Method: method, Params: mustMarshal(params)})
}

func (s *Server) writeJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.out.Write(append(b, '\n'))
}

func mustMarshal(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
