package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/skoowoo/axle/runtime"
)

type Server struct {
	version      string
	defaultModel string
	factory      SessionFactory
	admin        SessionAdmin
	models       ModelLister
	in           io.Reader
	out          io.Writer
	writeMu      sync.Mutex
	sessMu       sync.Mutex
	sessions     map[string]*activeSession

	capsMu sync.RWMutex
	caps   clientCaps

	modelMu      sync.Mutex
	cachedModels []runtime.ModelInfo

	nextReqID      atomic.Int64
	pendingMu      sync.Mutex
	pending        map[string]chan rpcMessage
	stdinClosed    chan struct{}
	stdinCloseOnce sync.Once
	wg             sync.WaitGroup
}

func NewServer(version string, factory SessionFactory, in io.Reader, out io.Writer) *Server {
	return &Server{
		version:     version,
		factory:     factory,
		in:          in,
		out:         out,
		sessions:    map[string]*activeSession{},
		pending:     map[string]chan rpcMessage{},
		stdinClosed: make(chan struct{}),
	}
}

func (s *Server) SetSessionAdmin(admin SessionAdmin) { s.admin = admin }

func (s *Server) SetModelLister(lister ModelLister) { s.models = lister }

func (s *Server) SetDefaultModel(model string) { s.defaultModel = strings.TrimSpace(model) }

func (s *Server) closeStdin() {
	s.stdinCloseOnce.Do(func() {
		close(s.stdinClosed)
	})
}

func (s *Server) Serve(ctx context.Context) error {
	serveCtx, serveCancel := context.WithCancel(ctx)
	var scanErr error
	defer func() {
		s.closeStdin()
		if ctx.Err() != nil || scanErr != nil {
			serveCancel()
		}
		s.wg.Wait()
		serveCancel()
		s.closeAll()
	}()

	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		if serveCtx.Err() != nil {
			return serveCtx.Err()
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
				Error:   &rpcError{Code: errCodeParse, Message: "parse error"},
			})
			continue
		}
		if msg.Method == "" && len(msg.ID) > 0 {
			key := rpcIDKey(msg.ID)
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
			s.dispatchLongRunning(serveCtx, msg)
			continue
		}
		s.handleMessage(serveCtx, msg)
	}
	scanErr = sc.Err()
	return scanErr
}

func (s *Server) isLongRunning(method string) bool {
	switch method {
	case "session/prompt", extResume:
		return true
	default:
		return false
	}
}

func (s *Server) dispatchLongRunning(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	if p.SessionID == "" {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: "sessionId is required"})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session: " + p.SessionID})
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	sess.mu.Lock()
	if sess.busy || sess.closing {
		sess.mu.Unlock()
		cancel()
		s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: "session is busy"})
		return
	}
	sess.runSeq++
	seq := sess.runSeq
	sess.busy = true
	sess.runCtx = runCtx
	sess.cancelFn = cancel
	sess.runDone = make(chan struct{})
	sess.runContextWindow = 0
	sess.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.releaseRun(sess, seq)
		switch msg.Method {
		case "session/prompt":
			s.handlePrompt(sess, seq, runCtx, msg)
		case extResume:
			s.handleSuspendResume(sess, seq, runCtx, msg)
		}
	}()
}

func (s *Server) releaseRun(sess *activeSession, seq uint64) {
	if sess == nil {
		return
	}
	var cleanup func()
	var done chan struct{}
	sess.mu.Lock()
	if sess.runSeq == seq && sess.busy {
		if sess.cancelFn != nil {
			sess.cancelFn()
		}
		sess.busy = false
		sess.runCtx = nil
		sess.cancelFn = nil
		sess.runContextWindow = 0
		done = sess.runDone
		sess.runDone = nil
		if sess.closing && sess.cleanup != nil {
			cleanup = sess.cleanup
			sess.cleanup = nil
		}
	}
	sess.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	if done != nil {
		close(done)
	}
}

func (s *Server) closeAll() {
	s.sessMu.Lock()
	cleanups := make([]func(), 0, len(s.sessions))
	for _, sess := range s.sessions {
		if fn, _ := s.detachSession(sess); fn != nil {
			cleanups = append(cleanups, fn)
		}
	}
	s.sessions = map[string]*activeSession{}
	s.sessMu.Unlock()
	for _, fn := range cleanups {
		fn()
	}
}

// detachSession marks sess closing, cancels any active run, and returns cleanup
// immediately if the session is idle. If a run is still active, cleanup is
// deferred to releaseRun and wait is closed only after both the run and its
// deferred cleanup finish.
func (s *Server) detachSession(sess *activeSession) (cleanup func(), wait <-chan struct{}) {
	if sess == nil {
		return nil, nil
	}
	sess.mu.Lock()
	sess.closing = true
	if sess.cancelFn != nil {
		sess.cancelFn()
	}
	if !sess.busy {
		cleanup = sess.cleanup
		sess.cleanup = nil
		sess.runCtx = nil
		sess.cancelFn = nil
	} else {
		wait = sess.runDone
	}
	sess.mu.Unlock()
	return cleanup, wait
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
	case "session/set_model":
		s.handleSetModel(ctx, msg)
	case "session/set_mode":
		s.handleSetMode(ctx, msg)
	case "session/set_config_option":
		s.handleSetConfigOption(ctx, msg)
	case "session/cancel":
		s.handleCancel(msg)
	case extSteer:
		s.handleSteer(msg, false)
	case extFollow:
		s.handleSteer(msg, true)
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
			s.reply(msg.ID, nil, &rpcError{Code: errCodeMethodNotFound, Message: "method not found: " + msg.Method})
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
			Meta map[string]any `json:"_meta"`
		} `json:"clientCapabilities"`
	}
	_ = json.Unmarshal(msg.Params, &p)

	caps := clientCaps{}
	if p.ClientCapabilities.Session != nil {
		caps.compaction = advertised(p.ClientCapabilities.Session.Compaction)
		caps.notices = advertised(p.ClientCapabilities.Session.Notices)
	}
	if v, ok := p.ClientCapabilities.Meta["local.axle/events"].(bool); ok && v {
		caps.axleEvents = true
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
				"additionalDirectories": map[string]any{},
				"systemPrompt": map[string]any{
					"mode": map[string]any{"override": map[string]any{}},
				},
			},
			"_meta": map[string]any{
				"local.axle/events":  true,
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

func rpcIDKey(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	var str string
	if err := json.Unmarshal(trimmed, &str); err == nil {
		return "s:" + str
	}
	return string(trimmed)
}

func rpcIDKeyString(id string) string {
	return "s:" + id
}
