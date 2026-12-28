package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// acpClient is a reference ACP v1 stdio client demonstrating how an external host
// integrates with `axle acp`:
//
//	Host Process
//	  ├── Spawn("axle", "acp") with stdin/stdout NDJSON-RPC 2.0 pipes (stderr for logs)
//	  ├── Reader goroutine demultiplexes stdout frames:
//	  │     ├── Responses     ──▶ resolve pending call by id
//	  │     ├── Notifications ──▶ OnUpdate / OnAxleEvent callbacks
//	  │     └── Requests      ──▶ OnPermission callback (async, never blocks reader)
//	  └── Typed session & prompt methods + clean EOF shutdown
type acpClient struct {
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	stdin     io.WriteCloser
	stderr    *lockedBuffer
	writeMu   sync.Mutex
	handlerWG sync.WaitGroup

	onUpdate     func(sessionID string, update map[string]any)
	onAxleEvent  func(raw json.RawMessage)
	onPermission func(ctx context.Context, req acpPermissionRequest) (acpPermissionOutcome, bool)

	nextID    atomic.Int64
	mu        sync.Mutex
	responses map[string]chan rpcEnvelope
	badLines  []string
	exitCh    chan error
	closed    atomic.Bool
}

type acpClientConfig struct {
	Binary       string
	Dir          string
	Env          []string
	OnUpdate     func(sessionID string, update map[string]any)
	OnAxleEvent  func(raw json.RawMessage)
	OnPermission func(ctx context.Context, req acpPermissionRequest) (acpPermissionOutcome, bool)
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *acpRPCError) Error() string {
	return fmt.Sprintf("acp rpc error %d: %s", e.Code, e.Message)
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpRPCError    `json:"error,omitempty"`
}

type acpPermissionRequest struct {
	ID        json.RawMessage
	SessionID string
	ToolCall  map[string]any
	Options   []map[string]any
	Reason    string
}

type acpPermissionOutcome struct {
	Outcome  string `json:"outcome"`            // "selected" | "cancelled"
	OptionID string `json:"optionId,omitempty"` // "allow_once" | "reject_once"
}

type acpInitOptions struct {
	Compaction bool
	Notices    bool
	AxleEvents bool
}

type acpInitResult struct {
	ProtocolVersion   int            `json:"protocolVersion"`
	AgentInfo         map[string]any `json:"agentInfo"`
	AgentCapabilities map[string]any `json:"agentCapabilities"`
}

type acpConfigOption struct {
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	Category     string           `json:"category"`
	Type         string           `json:"type"`
	CurrentValue string           `json:"currentValue"`
	Options      []map[string]any `json:"options"`
}

type acpSessionResult struct {
	SessionID     string            `json:"sessionId"`
	Modes         map[string]any    `json:"modes"`
	ConfigOptions []acpConfigOption `json:"configOptions"`
	Meta          map[string]any    `json:"_meta"`
}

type acpSessionSummary struct {
	SessionID             string   `json:"sessionId"`
	Cwd                   string   `json:"cwd"`
	Title                 string   `json:"title"`
	UpdatedAt             string   `json:"updatedAt"`
	AdditionalDirectories []string `json:"additionalDirectories"`
}

type acpPromptResult struct {
	StopReason string         `json:"stopReason"`
	Meta       map[string]any `json:"_meta"`
}

type acpPendingResult struct {
	Pending map[string]any `json:"pending"`
}

type acpForkResult struct {
	SessionID  string `json:"sessionId"`
	ForkedFrom string `json:"forkedFrom"`
}

func dialACP(cfg acpClientConfig) (*acpClient, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, cfg.Binary, "acp")
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start axle acp: %w", err)
	}

	c := &acpClient{
		cmd:          cmd,
		cancel:       cancel,
		stdin:        stdin,
		stderr:       stderr,
		onUpdate:     cfg.OnUpdate,
		onAxleEvent:  cfg.OnAxleEvent,
		onPermission: cfg.OnPermission,
		responses:    map[string]chan rpcEnvelope{},
		exitCh:       make(chan error, 1),
	}

	go c.readLoop(ctx, stdout)
	go func() {
		c.exitCh <- cmd.Wait()
	}()
	return c, nil
}

func (c *acpClient) readLoop(ctx context.Context, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var env rpcEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil || env.JSONRPC != "2.0" {
			c.mu.Lock()
			c.badLines = append(c.badLines, line)
			c.mu.Unlock()
			continue
		}
		switch {
		case env.Method == "" && len(env.ID) > 0:
			key := string(bytes.TrimSpace(env.ID))
			c.mu.Lock()
			ch := c.responses[key]
			delete(c.responses, key)
			c.mu.Unlock()
			if ch != nil {
				ch <- env
			}
		case env.Method != "" && len(env.ID) > 0:
			// Dispatch server-initiated requests asynchronously so the reader loop never stalls.
			c.handlerWG.Add(1)
			go func(req rpcEnvelope) {
				defer c.handlerWG.Done()
				c.handleServerRequest(ctx, req)
			}(env)
		case env.Method != "":
			c.handleNotification(env)
		}
	}
}

func (c *acpClient) handleNotification(env rpcEnvelope) {
	switch env.Method {
	case "session/update":
		if c.onUpdate == nil {
			return
		}
		var p struct {
			SessionID string         `json:"sessionId"`
			Update    map[string]any `json:"update"`
		}
		if json.Unmarshal(env.Params, &p) == nil {
			c.onUpdate(p.SessionID, p.Update)
		}
	case "_local.axle/session/event":
		if c.onAxleEvent != nil {
			c.onAxleEvent(env.Params)
		}
	}
}

func (c *acpClient) handleServerRequest(ctx context.Context, env rpcEnvelope) {
	if env.Method != "session/request_permission" {
		return
	}
	var p struct {
		SessionID string           `json:"sessionId"`
		ToolCall  map[string]any   `json:"toolCall"`
		Options   []map[string]any `json:"options"`
		Meta      struct {
			Reason string `json:"reason"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(env.Params, &p)
	req := acpPermissionRequest{
		ID:        env.ID,
		SessionID: p.SessionID,
		ToolCall:  p.ToolCall,
		Options:   p.Options,
		Reason:    p.Meta.Reason,
	}
	if c.onPermission == nil {
		_ = c.replyServer(env.ID, map[string]any{"outcome": acpPermissionOutcome{Outcome: "cancelled"}})
		return
	}
	outcome, reply := c.onPermission(ctx, req)
	if !reply {
		return
	}
	_ = c.replyServer(env.ID, map[string]any{"outcome": outcome})
}

func (c *acpClient) sendRaw(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return io.ErrClosedPipe
	}
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *acpClient) replyServer(id json.RawMessage, result any) error {
	return c.sendRaw(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func (c *acpClient) startCall(method string, params any) (chan rpcEnvelope, error) {
	id := c.nextID.Add(1)
	key := fmt.Sprintf("%d", id)
	ch := make(chan rpcEnvelope, 1)
	c.mu.Lock()
	c.responses[key] = ch
	c.mu.Unlock()
	if err := c.sendRaw(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.mu.Lock()
		delete(c.responses, key)
		c.mu.Unlock()
		return nil, err
	}
	return ch, nil
}

func (c *acpClient) call(ctx context.Context, method string, params any, out any) error {
	ch, err := c.startCall(method, params)
	if err != nil {
		return err
	}
	return c.awaitCall(ctx, ch, out)
}

func (c *acpClient) awaitCall(ctx context.Context, ch chan rpcEnvelope, out any) error {
	select {
	case env := <-ch:
		if env.Error != nil {
			return env.Error
		}
		if out != nil && len(env.Result) > 0 {
			if err := json.Unmarshal(env.Result, out); err != nil {
				return fmt.Errorf("decode result: %w", err)
			}
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w (stderr=%s)", ctx.Err(), c.stderr.String())
	}
}

func (c *acpClient) notify(method string, params any) error {
	return c.sendRaw(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

// --- Typed ACP v1 standard methods ---

func (c *acpClient) Initialize(ctx context.Context, opts acpInitOptions) (acpInitResult, error) {
	clientCaps := map[string]any{}
	sessCaps := map[string]any{}
	if opts.Compaction {
		sessCaps["compaction"] = map[string]any{}
	}
	if opts.Notices {
		sessCaps["notices"] = map[string]any{}
	}
	if len(sessCaps) > 0 {
		clientCaps["session"] = sessCaps
	}
	if opts.AxleEvents {
		clientCaps["_meta"] = map[string]any{"local.axle/events": true}
	}
	params := map[string]any{"protocolVersion": 1}
	if len(clientCaps) > 0 {
		params["clientCapabilities"] = clientCaps
	}
	var res acpInitResult
	err := c.call(ctx, "initialize", params, &res)
	return res, err
}

func (c *acpClient) NewSession(ctx context.Context, cwd string, meta map[string]any) (acpSessionResult, error) {
	params := map[string]any{"cwd": cwd}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	var res acpSessionResult
	err := c.call(ctx, "session/new", params, &res)
	return res, err
}

func (c *acpClient) LoadSession(ctx context.Context, sessionID, cwd string, meta map[string]any) (acpSessionResult, error) {
	params := map[string]any{"sessionId": sessionID, "cwd": cwd}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	var res acpSessionResult
	err := c.call(ctx, "session/load", params, &res)
	return res, err
}

func (c *acpClient) ResumeSession(ctx context.Context, sessionID, cwd string, meta map[string]any) (acpSessionResult, error) {
	params := map[string]any{"sessionId": sessionID, "cwd": cwd}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	var res acpSessionResult
	err := c.call(ctx, "session/resume", params, &res)
	return res, err
}

func (c *acpClient) ListSessions(ctx context.Context, cwd string) ([]acpSessionSummary, error) {
	params := map[string]any{}
	if cwd != "" {
		params["cwd"] = cwd
	}
	var res struct {
		Sessions []acpSessionSummary `json:"sessions"`
	}
	err := c.call(ctx, "session/list", params, &res)
	return res.Sessions, err
}

func (c *acpClient) CloseSession(ctx context.Context, sessionID string) error {
	return c.call(ctx, "session/close", map[string]any{"sessionId": sessionID}, nil)
}

func (c *acpClient) DeleteSession(ctx context.Context, sessionID string) error {
	return c.call(ctx, "session/delete", map[string]any{"sessionId": sessionID}, nil)
}

func (c *acpClient) SetModel(ctx context.Context, sessionID, modelID string) error {
	return c.call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": modelID}, nil)
}

func (c *acpClient) SetMode(ctx context.Context, sessionID, modeID string) error {
	return c.call(ctx, "session/set_mode", map[string]any{"sessionId": sessionID, "modeId": modeID}, nil)
}

func (c *acpClient) SetConfigOption(ctx context.Context, sessionID, configID, value string) ([]acpConfigOption, error) {
	var res struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	err := c.call(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  configID,
		"value":     value,
	}, &res)
	return res.ConfigOptions, err
}

func (c *acpClient) StartPrompt(sessionID, text string) (chan rpcEnvelope, error) {
	return c.startCall("session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": text}},
	})
}

func (c *acpClient) Prompt(ctx context.Context, sessionID, text string) (acpPromptResult, error) {
	var res acpPromptResult
	err := c.call(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": text}},
	}, &res)
	return res, err
}

func (c *acpClient) Cancel(sessionID string) error {
	return c.notify("session/cancel", map[string]any{"sessionId": sessionID})
}

// --- Typed Axle extension methods (_local.axle/*) ---

func (c *acpClient) Steer(ctx context.Context, sessionID, message string) (bool, error) {
	var res struct {
		Accepted bool `json:"accepted"`
	}
	err := c.call(ctx, "_local.axle/session/steer", map[string]any{
		"sessionId": sessionID,
		"message":   message,
	}, &res)
	return res.Accepted, err
}

func (c *acpClient) Pending(ctx context.Context, sessionID string) (acpPendingResult, error) {
	var res acpPendingResult
	err := c.call(ctx, "_local.axle/session/pending", map[string]any{"sessionId": sessionID}, &res)
	return res, err
}

func (c *acpClient) ResumePending(ctx context.Context, sessionID, token string, approved bool) (acpPromptResult, error) {
	var res acpPromptResult
	err := c.call(ctx, "_local.axle/session/resume", map[string]any{
		"sessionId": sessionID,
		"token":     token,
		"approved":  approved,
	}, &res)
	return res, err
}

func (c *acpClient) Compact(ctx context.Context, sessionID string) (string, error) {
	var res struct {
		Summary string `json:"summary"`
	}
	err := c.call(ctx, "_local.axle/session/compact", map[string]any{"sessionId": sessionID}, &res)
	return res.Summary, err
}

func (c *acpClient) Fork(ctx context.Context, sessionID string) (acpForkResult, error) {
	var res acpForkResult
	err := c.call(ctx, "_local.axle/session/fork", map[string]any{"sessionId": sessionID}, &res)
	return res, err
}

func (c *acpClient) Skills(ctx context.Context, sessionID string) ([]map[string]any, error) {
	var res struct {
		Skills []map[string]any `json:"skills"`
	}
	err := c.call(ctx, "_local.axle/session/skills", map[string]any{"sessionId": sessionID}, &res)
	return res.Skills, err
}

// --- Graceful shutdown & diagnostics ---

func (c *acpClient) Close(timeout time.Duration) error {
	if !c.closed.Swap(true) {
		c.writeMu.Lock()
		_ = c.stdin.Close()
		c.writeMu.Unlock()
	}
	select {
	case err := <-c.exitCh:
		c.cancel()
		c.handlerWG.Wait()
		c.mu.Lock()
		bad := append([]string(nil), c.badLines...)
		c.mu.Unlock()
		if len(bad) > 0 {
			return fmt.Errorf("stdout emitted non-JSON-RPC lines: %q (stderr=%s)", bad, c.stderr.String())
		}
		return err
	case <-time.After(timeout):
		c.cancel()
		return fmt.Errorf("timeout waiting for axle acp to exit (stderr=%s)", c.stderr.String())
	}
}

func (c *acpClient) ForceClose() {
	if !c.closed.Swap(true) {
		c.writeMu.Lock()
		_ = c.stdin.Close()
		c.writeMu.Unlock()
	}
	c.cancel()
	select {
	case <-c.exitCh:
	case <-time.After(2 * time.Second):
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
	}
}

func isRPCErrorCode(err error, code int) bool {
	var re *acpRPCError
	return errors.As(err, &re) && re.Code == code
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
