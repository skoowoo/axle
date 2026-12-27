package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/skoowoo/axle/runtime"
)

type Server struct {
	version  string
	factory  SessionFactory
	admin    SessionAdmin
	models   ModelLister
	in       io.Reader
	out      io.Writer
	writeMu  sync.Mutex
	sessMu   sync.Mutex
	sessions map[string]*activeSession

	capsMu sync.RWMutex
	caps   clientCaps

	modelMu      sync.Mutex
	cachedModels []runtime.ModelInfo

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

func (s *Server) SetSessionAdmin(admin SessionAdmin) { s.admin = admin }

func (s *Server) SetModelLister(lister ModelLister) { s.models = lister }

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
			s.writeJSON(rpcMessage{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}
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
		if s.isLongRunning(msg.Method) {
			if !s.claimRun(ctx, msg) {
				continue
			}
			s.wg.Add(1)
			go func(m rpcMessage) {
				defer s.wg.Done()
				defer s.releaseRun(m)
				s.handleMessage(ctx, m)
			}(msg)
			continue
		}
		s.handleMessage(ctx, msg)
	}
	s.wg.Wait()
	return sc.Err()
}

func (s *Server) isLongRunning(method string) bool {
	switch method {
	case "session/prompt", extResume:
		return true
	default:
		return false
	}
}

func (s *Server) closeAll() {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for _, sess := range s.sessions {
		s.closeSessionLocked(sess)
	}
	s.sessions = map[string]*activeSession{}
}

func (s *Server) closeSessionLocked(sess *activeSession) {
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
	cleanup := sess.cleanup
	sess.cleanup = nil
	sess.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
}

func (s *Server) handleMessage(ctx context.Context, msg rpcMessage) {
	switch msg.Method {
	case "initialize":
		s.handleInitialize(msg)
	case "session/new":
		s.handleSessionOpen(ctx, msg, sessionNew)
	case "session/load":
		s.handleSessionOpen(ctx, msg, sessionLoad)
	case "session/resume":
		s.handleSessionOpen(ctx, msg, sessionResume)
	case "session/list":
		s.handleSessionList(ctx, msg)
	case "session/close":
		s.handleSessionClose(msg)
	case "session/delete":
		s.handleSessionDelete(ctx, msg)
	case "session/options":
		s.handleSessionOptions(ctx, msg)
	case "session/set_model":
		s.handleSetModel(msg)
	case "session/set_mode":
		s.handleSetMode(msg)
	case "session/set_config_option":
		s.handleSetConfigOption(msg)
	case "session/prompt":
		s.handlePrompt(ctx, msg)
	case "session/cancel":
		s.handleCancel(msg)
	case extSteer:
		s.handleSteer(msg, false)
	case extFollow:
		s.handleSteer(msg, true)
	case extResume:
		s.handleAxleResume(ctx, msg)
	case extPending:
		s.handlePending(ctx, msg)
	case extCancel:
		s.handleCancelPending(ctx, msg)
	case extCompact:
		s.handleCompact(ctx, msg)
	case extFork:
		s.handleFork(ctx, msg)
	case extSkills:
		s.handleSkills(ctx, msg)
	case extMCP:
		s.handleMCP(msg)
	default:
		if len(msg.ID) > 0 {
			s.reply(msg.ID, nil, &rpcError{Code: -32601, Message: "method not found: " + msg.Method})
		}
	}
}

func (s *Server) handleInitialize(msg rpcMessage) {
	var p struct {
		ProtocolVersion    int `json:"protocolVersion"`
		ClientCapabilities struct {
			Session *struct {
				Compaction json.RawMessage `json:"compaction"`
				Notices    json.RawMessage `json:"notices"`
			} `json:"session"`
		} `json:"clientCapabilities"`
	}
	_ = json.Unmarshal(msg.Params, &p)

	caps := clientCaps{}
	if p.ClientCapabilities.Session != nil {
		caps.compaction = advertised(p.ClientCapabilities.Session.Compaction)
		caps.notices = advertised(p.ClientCapabilities.Session.Notices)
	}
	s.capsMu.Lock()
	s.caps = caps
	s.capsMu.Unlock()

	s.reply(msg.ID, map[string]any{
		"protocolVersion": ProtocolVersion,
		"agentInfo": map[string]string{
			"name":    "axle",
			"title":   "Axle",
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
			"sessionCapabilities": map[string]any{
				"list":                  map[string]any{},
				"delete":                map[string]any{},
				"resume":                map[string]any{},
				"close":                 map[string]any{},
				"options":               map[string]any{},
				"additionalDirectories": map[string]any{},
				"systemPrompt": map[string]any{
					"mode": map[string]any{"override": map[string]any{}},
				},
			},
			"_meta": map[string]any{
				"local.axle/steer":   true,
				"local.axle/resume":  true,
				"local.axle/compact": true,
				"local.axle/fork":    true,
				"local.axle/pending": true,
				"local.axle/skills":  true,
				"local.axle/mcp":     true,
			},
		},
		"authMethods": []any{},
	}, nil)
}

func advertised(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	return true
}

func (s *Server) clientCaps() clientCaps {
	s.capsMu.RLock()
	defer s.capsMu.RUnlock()
	return s.caps
}

func (s *Server) claimRun(ctx context.Context, msg rpcMessage) bool {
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

func (s *Server) markIdle(sessionID string) {
	if sessionID == "" {
		return
	}
	sess := s.getSession(sessionID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	sess.busy = false
	sess.mu.Unlock()
}

func (s *Server) releaseRun(msg rpcMessage) {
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
