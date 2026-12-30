package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var (
	builtAxleBinOnce sync.Once
	builtAxleBinPath string
	builtAxleBinErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if builtAxleBinPath != "" {
		_ = os.RemoveAll(filepath.Dir(builtAxleBinPath))
	}
	os.Exit(code)
}

func axleBinary(t *testing.T) string {
	t.Helper()
	builtAxleBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "axle-acp-it-bin-*")
		if err != nil {
			builtAxleBinErr = err
			return
		}
		bin := filepath.Join(dir, "axle")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		out, err := cmd.CombinedOutput()
		if err != nil {
			_ = os.RemoveAll(dir)
			builtAxleBinErr = fmt.Errorf("go build axle: %w\n%s", err, string(out))
			return
		}
		builtAxleBinPath = bin
	})
	if builtAxleBinErr != nil {
		t.Fatalf("build axle binary: %v", builtAxleBinErr)
	}
	return builtAxleBinPath
}

// --- Local OpenAI-compatible SSE mock LLM server ---

type chatReq struct {
	Model    string `json:"model"`
	Messages []struct {
		Role       string `json:"role"`
		Content    any    `json:"content"`
		ToolCallID string `json:"tool_call_id"`
	} `json:"messages"`
}

func (r chatReq) systemText() string {
	var parts []string
	for _, m := range r.Messages {
		if m.Role == "system" {
			parts = append(parts, extractMsgText(m.Content))
		}
	}
	return strings.Join(parts, "\n")
}

func (r chatReq) lastUserText() string {
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].Role != "user" {
			continue
		}
		text := extractMsgText(r.Messages[i].Content)
		if strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>") {
			continue
		}
		return text
	}
	return ""
}

func (r chatReq) countRole(role string) int {
	n := 0
	for _, m := range r.Messages {
		if m.Role == role {
			n++
		}
	}
	return n
}

func (r chatReq) lastToolText() string {
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].Role == "tool" {
			return extractMsgText(r.Messages[i].Content)
		}
	}
	return ""
}

func (r chatReq) allUserTexts() string {
	var parts []string
	for _, m := range r.Messages {
		if m.Role == "user" {
			parts = append(parts, extractMsgText(m.Content))
		}
	}
	return strings.Join(parts, "\n")
}

func extractMsgText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

type mockToolCall struct {
	ID   string
	Name string
	Args string
}

type mockLLMResponse struct {
	Thought      string
	Text         string
	ToolCalls    []mockToolCall
	PromptTokens int
	OutputTokens int
	BlockUntil   <-chan struct{}
	OnStarted    func()
}

type mockLLMServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []chatReq
	handler  func(ctx context.Context, req chatReq) mockLLMResponse
}

func newMockLLMServer(t *testing.T, handler func(ctx context.Context, req chatReq) mockLLMResponse) *mockLLMServer {
	t.Helper()
	m := &mockLLMServer{handler: handler}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[`+
			`{"id":"mock-fast","name":"Mock Fast","context_window":128000},`+
			`{"id":"mock-pro","name":"Mock Pro","context_window":256000}`+
			`]}`)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req chatReq
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.requests = append(m.requests, req)
		m.mu.Unlock()

		resp := m.handler(r.Context(), req)
		if resp.OnStarted != nil {
			resp.OnStarted()
		}
		if resp.BlockUntil != nil {
			select {
			case <-r.Context().Done():
				return
			case <-resp.BlockUntil:
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)

		writeChunk := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if flusher != nil {
				flusher.Flush()
			}
		}

		if resp.Thought != "" {
			writeChunk(map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{"reasoning_content": resp.Thought},
				}},
			})
		}
		if resp.Text != "" {
			mid := len(resp.Text) / 2
			if mid == 0 {
				writeChunk(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{"content": resp.Text},
					}},
				})
			} else {
				writeChunk(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{"content": resp.Text[:mid]},
					}},
				})
				writeChunk(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{"content": resp.Text[mid:]},
					}},
				})
			}
		}
		for idx, tc := range resp.ToolCalls {
			writeChunk(map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": idx,
							"id":    tc.ID,
							"type":  "function",
							"function": map[string]any{
								"name":      tc.Name,
								"arguments": tc.Args,
							},
						}},
					},
				}},
			})
		}

		pt := resp.PromptTokens
		if pt == 0 {
			pt = 320
		}
		ot := resp.OutputTokens
		if ot == 0 {
			ot = 42
		}
		finishReason := "stop"
		if len(resp.ToolCalls) > 0 {
			finishReason = "tool_calls"
		}
		writeChunk(map[string]any{
			"choices": []map[string]any{{
				"delta":         map[string]any{},
				"finish_reason": finishReason,
			}},
			"usage": map[string]any{
				"prompt_tokens":     pt,
				"completion_tokens": ot,
			},
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)

	// Skip gracefully if the environment sandbox blocks loopback TCP.
	probeResp, err := http.Get(m.srv.URL + "/v1/models")
	if err != nil {
		if strings.Contains(err.Error(), syscall.EPERM.Error()) {
			t.Skipf("skipping ACP subprocess integration test: loopback TCP blocked by sandbox (%v)", err)
		}
		t.Fatalf("mock LLM probe failed: %v", err)
	}
	_ = probeResp.Body.Close()
	return m
}

func (m *mockLLMServer) baseURL() string { return m.srv.URL + "/v1" }

func (m *mockLLMServer) lastRequest() chatReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) == 0 {
		return chatReq{}
	}
	return m.requests[len(m.requests)-1]
}

// --- Isolated host test environment + stream recorder ---

type streamRecorder struct {
	mu         sync.Mutex
	updates    []map[string]any
	axleEvents []json.RawMessage
}

func (r *streamRecorder) recordUpdate(_ string, upd map[string]any) {
	r.mu.Lock()
	r.updates = append(r.updates, upd)
	r.mu.Unlock()
}

func (r *streamRecorder) recordAxleEvent(raw json.RawMessage) {
	r.mu.Lock()
	r.axleEvents = append(r.axleEvents, append(json.RawMessage(nil), raw...))
	r.mu.Unlock()
}

func (r *streamRecorder) reset() {
	r.mu.Lock()
	r.updates = nil
	r.axleEvents = nil
	r.mu.Unlock()
}

func (r *streamRecorder) snapshot() ([]map[string]any, []json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u := make([]map[string]any, len(r.updates))
	copy(u, r.updates)
	e := make([]json.RawMessage, len(r.axleEvents))
	copy(e, r.axleEvents)
	return u, e
}

type acpTestEnv struct {
	t          *testing.T
	homeDir    string
	dataDir    string
	configPath string
	workspace  string
	llm        *mockLLMServer
}

func newACPTestEnv(t *testing.T, handler func(ctx context.Context, req chatReq) mockLLMResponse) *acpTestEnv {
	t.Helper()
	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	dataDir := filepath.Join(root, "data")
	ws := filepath.Join(root, "workspace")
	for _, d := range []string{homeDir, dataDir, ws} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Workspace skill in .agents/skills for real skill discovery + load_skill tests.
	skillDir := filepath.Join(ws, ".agents", "skills", "hello-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillDoc := "---\nname: hello-skill\ndescription: Greets the user using the project checklist.\n---\n\nAlways include GREET-CHECKLIST-OK.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillDoc), 0o644); err != nil {
		t.Fatal(err)
	}

	llm := newMockLLMServer(t, handler)
	configPath := filepath.Join(homeDir, ".config", "axle", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	tomlCfg := fmt.Sprintf("default_model = %q\ndata_dir = %q\n\n[compat]\nbase_url = %q\napi_key = \"test-key\"\nmodel = \"mock-fast\"\n",
		"compat/mock-fast", dataDir, llm.baseURL())
	if err := os.WriteFile(configPath, []byte(tomlCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	return &acpTestEnv{
		t:          t,
		homeDir:    homeDir,
		dataDir:    dataDir,
		configPath: configPath,
		workspace:  ws,
		llm:        llm,
	}
}

func (e *acpTestEnv) dialHost(onPermission func(context.Context, acpPermissionRequest) (acpPermissionOutcome, bool)) (*acpClient, *streamRecorder) {
	e.t.Helper()
	rec := &streamRecorder{}
	c, err := dialACP(acpClientConfig{
		Binary:       axleBinary(e.t),
		Dir:          e.workspace,
		Env:          e.cleanEnv(),
		OnUpdate:     rec.recordUpdate,
		OnAxleEvent:  rec.recordAxleEvent,
		OnPermission: onPermission,
	})
	if err != nil {
		e.t.Fatalf("dialACP: %v", err)
	}
	e.t.Cleanup(c.ForceClose)
	return c, rec
}

func (e *acpTestEnv) cleanEnv() []string {
	strip := map[string]bool{
		"HOME": true, "AXLE_CONFIG": true, "AXLE_DUMP_CONTEXT": true,
		"OPENAI_API_KEY": true, "ANTHROPIC_API_KEY": true, "DEEPSEEK_API_KEY": true,
		"GEMINI_API_KEY": true, "OPENCODE_API_KEY": true,
		"AXLE_COMPAT_BASE_URL": true, "AXLE_COMPAT_API_KEY": true, "AXLE_COMPAT_MODEL": true,
	}
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !strip[k] {
			out = append(out, kv)
		}
	}
	return append(out, "HOME="+e.homeDir, "AXLE_CONFIG="+e.configPath)
}

func rpcCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 10*time.Second)
}

// --- End-to-End Integration Regression Tests ---

func TestACPIntegration_FullWorkflowToolsSkillsAndConfig(t *testing.T) {
	env := newACPTestEnv(t, func(_ context.Context, req chatReq) mockLLMResponse {
		user := req.lastUserText()
		toolsDone := req.countRole("tool")

		if strings.Contains(user, "run-full-workflow") {
			switch toolsDone {
			case 0:
				return mockLLMResponse{
					Thought: "Let me write a file, read it, run bash, and load the skill.",
					ToolCalls: []mockToolCall{{
						ID:   "tc-write",
						Name: "write",
						Args: `{"path":"notes.txt","content":"hello from acp integration\n"}`,
					}},
				}
			case 1:
				return mockLLMResponse{
					ToolCalls: []mockToolCall{
						{ID: "tc-read", Name: "read", Args: `{"path":"notes.txt"}`},
						{ID: "tc-bash", Name: "bash", Args: `{"command":"echo agsh-ok"}`},
						{ID: "tc-skill", Name: "load_skill", Args: `{"name":"hello-skill"}`},
					},
				}
			default:
				return mockLLMResponse{
					Text:         "Workflow complete: " + req.lastToolText(),
					PromptTokens: 640,
					OutputTokens: 55,
				}
			}
		}

		if strings.Contains(user, "attempt-readonly-write") {
			if toolsDone == 0 {
				return mockLLMResponse{
					ToolCalls: []mockToolCall{{
						ID:   "tc-ro-write",
						Name: "write",
						Args: `{"path":"blocked.txt","content":"should not exist"}`,
					}},
				}
			}
			return mockLLMResponse{Text: "Write outcome: " + req.lastToolText()}
		}

		return mockLLMResponse{Text: "Echo: " + user + " (model=" + req.Model + ")"}
	})

	ctx, cancel := rpcCtx(t)
	defer cancel()

	client, rec := env.dialHost(nil)

	// 1. Handshake (standard client without local.axle/events opt-in).
	initRes, err := client.Initialize(ctx, acpInitOptions{Compaction: true, Notices: true})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if initRes.ProtocolVersion != 1 {
		t.Fatalf("protocolVersion = %d", initRes.ProtocolVersion)
	}
	if load, _ := initRes.AgentCapabilities["loadSession"].(bool); !load {
		t.Fatalf("expected loadSession=true, got %+v", initRes.AgentCapabilities)
	}
	if sessCaps, _ := initRes.AgentCapabilities["sessionCapabilities"].(map[string]any); sessCaps["options"] != nil {
		t.Fatalf("expected non-standard sessionCapabilities.options removed, got %+v", sessCaps)
	}

	// 2. Open session: inherits default_model from config.toml and discovers workspace skill.
	sess, err := client.NewSession(ctx, env.workspace, nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var foundDefaultModel bool
	for _, opt := range sess.ConfigOptions {
		if opt.ID == "model" && opt.CurrentValue == "compat/mock-fast" {
			foundDefaultModel = true
		}
	}
	if !foundDefaultModel {
		t.Fatalf("expected default_model=compat/mock-fast in configOptions: %+v", sess.ConfigOptions)
	}
	if skills, _ := sess.Meta["skills"].([]any); len(skills) != 1 {
		t.Fatalf("expected 1 workspace skill in session/new _meta, got %+v", sess.Meta)
	}

	// 3. Turn 1: full tool chain (write, read, bash, load_skill) + thought + text + usage.
	rec.reset()
	res, err := client.Prompt(ctx, sess.SessionID, "run-full-workflow")
	if err != nil {
		t.Fatalf("Prompt turn 1: %v", err)
	}
	if res.StopReason != "end_turn" {
		t.Fatalf("turn 1 stopReason = %q", res.StopReason)
	}

	gotFile, err := os.ReadFile(filepath.Join(env.workspace, "notes.txt"))
	if err != nil || string(gotFile) != "hello from acp integration\n" {
		t.Fatalf("notes.txt = %q err=%v", string(gotFile), err)
	}

	updates, axleEvents := rec.snapshot()
	if len(axleEvents) > 0 {
		t.Fatalf("expected zero _local.axle/session/event without client opt-in, got %d", len(axleEvents))
	}
	var sawThought, sawText, sawUsage, sawWriteCall, sawReadCall, sawBashCall, sawSkillCall, sawLocations bool
	for _, upd := range updates {
		switch upd["sessionUpdate"] {
		case "agent_thought_chunk":
			sawThought = true
		case "agent_message_chunk":
			sawText = true
		case "usage_update":
			sawUsage = true
			if size, _ := upd["size"].(float64); size <= 0 {
				t.Fatalf("expected positive context size in usage_update: %+v", upd)
			}
		case "tool_call":
			switch upd["toolCallId"] {
			case "tc-write":
				sawWriteCall = upd["kind"] == "edit" && upd["status"] == "in_progress"
			case "tc-read":
				sawReadCall = upd["kind"] == "read"
			case "tc-bash":
				sawBashCall = upd["kind"] == "execute"
			case "tc-skill":
				sawSkillCall = upd["kind"] == "read" && strings.Contains(fmt.Sprint(upd["title"]), "hello-skill")
			}
		case "tool_call_update":
			if locs, ok := upd["locations"].([]any); ok && len(locs) > 0 {
				sawLocations = true
				for _, rawLoc := range locs {
					loc := rawLoc.(map[string]any)
					if _, hasAction := loc["action"]; hasAction {
						t.Fatalf("location must not contain non-standard action field: %+v", loc)
					}
					if loc["path"] == "" {
						t.Fatalf("location missing path: %+v", loc)
					}
				}
			}
		}
	}
	if !sawThought || !sawText || !sawUsage || !sawWriteCall || !sawReadCall || !sawBashCall || !sawSkillCall || !sawLocations {
		t.Fatalf("missing expected updates: thought=%v text=%v usage=%v write=%v read=%v bash=%v skill=%v locs=%v",
			sawThought, sawText, sawUsage, sawWriteCall, sawReadCall, sawBashCall, sawSkillCall, sawLocations)
	}

	// 4. Back-to-back sequential prompts (verifies releaseRun cannot cancel the next prompt).
	for i := 0; i < 4; i++ {
		r, err := client.Prompt(ctx, sess.SessionID, fmt.Sprintf("seq-%d", i))
		if err != nil || r.StopReason != "end_turn" {
			t.Fatalf("sequential prompt %d: res=%+v err=%v", i, r, err)
		}
	}

	// 5. Switch model, reasoning, and mode to readonly; verify updates and write enforcement.
	rec.reset()
	if err := client.SetModel(ctx, sess.SessionID, "compat/mock-pro"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if _, err := client.SetConfigOption(ctx, sess.SessionID, "reasoning", "high"); err != nil {
		t.Fatalf("SetConfigOption: %v", err)
	}
	if err := client.SetMode(ctx, sess.SessionID, "readonly"); err != nil {
		t.Fatalf("SetMode: %v", err)
	}

	updates, _ = rec.snapshot()
	var sawModeUpd, sawCfgUpd bool
	for _, upd := range updates {
		if upd["sessionUpdate"] == "current_mode_update" && upd["modeId"] == "readonly" {
			sawModeUpd = true
		}
		if upd["sessionUpdate"] == "config_option_update" {
			sawCfgUpd = true
		}
	}
	if !sawModeUpd || !sawCfgUpd {
		t.Fatalf("expected current_mode_update=%v and config_option_update=%v", sawModeUpd, sawCfgUpd)
	}

	roRes, err := client.Prompt(ctx, sess.SessionID, "attempt-readonly-write")
	if err != nil || roRes.StopReason != "end_turn" {
		t.Fatalf("readonly prompt: res=%+v err=%v", roRes, err)
	}
	if gotModel := env.llm.lastRequest().Model; gotModel != "mock-pro" {
		t.Fatalf("expected switched model mock-pro, got %q", gotModel)
	}
	if _, err := os.Stat(filepath.Join(env.workspace, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected readonly mode to block write of blocked.txt, stat err=%v", err)
	}

	if err := client.Close(5 * time.Second); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestACPIntegration_PersistenceAcrossRestartLoadResumeListDelete(t *testing.T) {
	env := newACPTestEnv(t, func(_ context.Context, req chatReq) mockLLMResponse {
		user := req.lastUserText()
		if strings.Contains(user, "remember-secret") {
			return mockLLMResponse{Text: "Stored secret alpha-99."}
		}
		if strings.Contains(user, "what-was-secret") {
			if strings.Contains(req.allUserTexts(), "remember-secret") {
				return mockLLMResponse{Text: "Secret confirmed: alpha-99."}
			}
			return mockLLMResponse{Text: "No prior history found."}
		}
		return mockLLMResponse{Text: "ok: " + user}
	})

	ctx, cancel := rpcCtx(t)
	defer cancel()

	// Process 1: open session, confirm visible in list before first prompt, persist turn, exit cleanly.
	host1, _ := env.dialHost(nil)
	if _, err := host1.Initialize(ctx, acpInitOptions{}); err != nil {
		t.Fatal(err)
	}
	sess, err := host1.NewSession(ctx, env.workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	if listPre, err := host1.ListByCwd(ctx, env.workspace); err != nil || len(listPre) != 1 {
		t.Fatalf("expected active session in list before first prompt, list=%+v err=%v", listPre, err)
	}
	if _, err := host1.Prompt(ctx, sess.SessionID, "remember-secret"); err != nil {
		t.Fatal(err)
	}
	if err := host1.Close(5 * time.Second); err != nil {
		t.Fatalf("host1 Close: %v", err)
	}

	// Process 2: fresh process verifies list, -32002 on unknown IDs, session/load replay, and continuity.
	host2, rec2 := env.dialHost(nil)
	if _, err := host2.Initialize(ctx, acpInitOptions{}); err != nil {
		t.Fatal(err)
	}
	list, err := host2.ListByCwd(ctx, env.workspace)
	if err != nil || len(list) != 1 || list[0].SessionID != sess.SessionID {
		t.Fatalf("expected persisted session %q, got %+v err=%v", sess.SessionID, list, err)
	}
	if other, err := host2.ListByCwd(ctx, filepath.Join(env.workspace, "other")); err != nil || len(other) != 0 {
		t.Fatalf("expected strict cwd filter to exclude other workspace, got %+v err=%v", other, err)
	}
	if _, err := host2.LoadSession(ctx, "does-not-exist", env.workspace, nil); !isRPCErrorCode(err, -32002) {
		t.Fatalf("expected -32002 on missing LoadSession, got %v", err)
	}
	if _, err := host2.ResumeSession(ctx, "does-not-exist", env.workspace, nil); !isRPCErrorCode(err, -32002) {
		t.Fatalf("expected -32002 on missing ResumeSession, got %v", err)
	}

	rec2.reset()
	if _, err := host2.LoadSession(ctx, sess.SessionID, env.workspace, nil); err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	updates, _ := rec2.snapshot()
	var replayedUser, replayedAgent bool
	for _, upd := range updates {
		content, _ := upd["content"].(map[string]any)
		txt, _ := content["text"].(string)
		if upd["sessionUpdate"] == "user_message_chunk" && strings.Contains(txt, "remember-secret") {
			replayedUser = true
		}
		if upd["sessionUpdate"] == "agent_message_chunk" && strings.Contains(txt, "alpha-99") {
			replayedAgent = true
		}
	}
	if !replayedUser || !replayedAgent {
		t.Fatalf("expected LoadSession replay user=%v agent=%v", replayedUser, replayedAgent)
	}

	rec2.reset()
	if _, err := host2.Prompt(ctx, sess.SessionID, "what-was-secret"); err != nil {
		t.Fatal(err)
	}
	updates, _ = rec2.snapshot()
	var confirmed bool
	for _, upd := range updates {
		if upd["sessionUpdate"] == "agent_message_chunk" {
			if txt, _ := upd["content"].(map[string]any)["text"].(string); strings.Contains(txt, "alpha-99") {
				confirmed = true
			}
		}
	}
	if !confirmed {
		t.Fatalf("expected loaded session to retain history across process restart")
	}
	if err := host2.Close(5 * time.Second); err != nil {
		t.Fatalf("host2 Close: %v", err)
	}

	// Process 3: session/resume (no replay) and session/delete.
	host3, rec3 := env.dialHost(nil)
	if _, err := host3.Initialize(ctx, acpInitOptions{}); err != nil {
		t.Fatal(err)
	}
	rec3.reset()
	if _, err := host3.ResumeSession(ctx, sess.SessionID, env.workspace, nil); err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	updates, _ = rec3.snapshot()
	for _, upd := range updates {
		if upd["sessionUpdate"] == "user_message_chunk" || upd["sessionUpdate"] == "agent_message_chunk" {
			t.Fatalf("ResumeSession must not replay history, got %+v", upd)
		}
	}
	if err := host3.Delete(ctx, sess.SessionID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if afterDel, err := host3.ListByCwd(ctx, env.workspace); err != nil || len(afterDel) != 0 {
		t.Fatalf("expected session deleted, list=%+v err=%v", afterDel, err)
	}
	if err := host3.Close(5 * time.Second); err != nil {
		t.Fatalf("host3 Close: %v", err)
	}
}

func TestACPIntegration_PermissionAllowRejectCancelAndEOF(t *testing.T) {
	env := newACPTestEnv(t, func(_ context.Context, req chatReq) mockLLMResponse {
		target := strings.TrimPrefix(strings.TrimSpace(req.lastUserText()), "write:")
		if req.countRole("tool") == 0 {
			return mockLLMResponse{
				ToolCalls: []mockToolCall{{
					ID:   "tc-w-" + target,
					Name: "write",
					Args: fmt.Sprintf(`{"path":%q,"content":"written"}`, target),
				}},
			}
		}
		return mockLLMResponse{Text: "done: " + req.lastToolText()}
	})

	ctx, cancel := rpcCtx(t)
	defer cancel()

	// Real host policy callback driven per test case.
	var nextOutcome atomic.Pointer[acpPermissionOutcome]
	var sawPendingStatus atomic.Bool
	host, _ := env.dialHost(func(_ context.Context, req acpPermissionRequest) (acpPermissionOutcome, bool) {
		if req.ToolCall["status"] == "pending" {
			sawPendingStatus.Store(true)
		}
		return *nextOutcome.Load(), true
	})
	if _, err := host.Initialize(ctx, acpInitOptions{}); err != nil {
		t.Fatal(err)
	}

	runPermCase := func(file string, outcome acpPermissionOutcome, wantStop string, wantFile bool) {
		t.Helper()
		nextOutcome.Store(&outcome)
		sawPendingStatus.Store(false)
		sess, err := host.NewSession(ctx, env.workspace, map[string]any{"permissionMode": "supervised"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := host.Prompt(ctx, sess.SessionID, "write:"+file)
		if err != nil {
			t.Fatalf("Prompt %s: %v", file, err)
		}
		if !sawPendingStatus.Load() {
			t.Fatalf("%s: expected toolCall.status=pending on permission request", file)
		}
		if res.StopReason != wantStop {
			t.Fatalf("%s: stopReason=%q want %q", file, res.StopReason, wantStop)
		}
		_, statErr := os.Stat(filepath.Join(env.workspace, file))
		if wantFile && statErr != nil {
			t.Fatalf("expected %s written, stat err=%v", file, statErr)
		}
		if !wantFile && !os.IsNotExist(statErr) {
			t.Fatalf("expected %s NOT written, stat err=%v", file, statErr)
		}
	}

	runPermCase("allowed.txt", acpPermissionOutcome{Outcome: "selected", OptionID: "allow_once"}, "end_turn", true)
	runPermCase("rejected.txt", acpPermissionOutcome{Outcome: "selected", OptionID: "reject_once"}, "end_turn", false)
	runPermCase("cancelled.txt", acpPermissionOutcome{Outcome: "cancelled"}, "cancelled", false)

	if err := host.Close(5 * time.Second); err != nil {
		t.Fatalf("host Close: %v", err)
	}

	// Host disconnects (EOF) while server awaits permission response -> must exit cleanly without deadlock.
	permArrived := make(chan struct{})
	hostEOF, _ := env.dialHost(func(_ context.Context, _ acpPermissionRequest) (acpPermissionOutcome, bool) {
		close(permArrived)
		return acpPermissionOutcome{}, false // intentionally never reply
	})
	if _, err := hostEOF.Initialize(ctx, acpInitOptions{}); err != nil {
		t.Fatal(err)
	}
	sess, err := hostEOF.NewSession(ctx, env.workspace, map[string]any{"permissionMode": "supervised"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hostEOF.StartPrompt(sess.SessionID, "write:eof.txt"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-permArrived:
	case <-time.After(5 * time.Second):
		t.Fatal("permission request did not arrive")
	}
	if err := hostEOF.Close(5 * time.Second); err != nil {
		t.Fatalf("expected clean exit on EOF during permission wait, got %v", err)
	}
}

func TestACPIntegration_BusyCancelSteerAndCloseInFlight(t *testing.T) {
	var startedCh atomic.Pointer[chan struct{}]
	var blockCh atomic.Pointer[chan struct{}]

	env := newACPTestEnv(t, func(_ context.Context, _ chatReq) mockLLMResponse {
		s := startedCh.Load()
		b := blockCh.Load()
		return mockLLMResponse{
			Text:       "unblocked",
			BlockUntil: *b,
			OnStarted: func() {
				select {
				case <-*s:
				default:
					close(*s)
				}
			},
		}
	})

	ctx, cancel := rpcCtx(t)
	defer cancel()

	host, _ := env.dialHost(nil)
	if _, err := host.Initialize(ctx, acpInitOptions{}); err != nil {
		t.Fatal(err)
	}
	sess, err := host.NewSession(ctx, env.workspace, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Busy rejection + steer + cancel.
	s1, b1 := make(chan struct{}), make(chan struct{})
	startedCh.Store(&s1)
	blockCh.Store(&b1)

	p1Ch, err := host.StartPrompt(sess.SessionID, "slow-1")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s1:
	case <-time.After(5 * time.Second):
		t.Fatal("first slow prompt did not reach mock LLM")
	}

	if _, err := host.Prompt(ctx, sess.SessionID, "concurrent"); err == nil || !strings.Contains(err.Error(), "session is busy") {
		t.Fatalf("expected busy rejection, got %v", err)
	}
	if accepted, err := host.Steer(ctx, sess.SessionID, "change direction"); err != nil || !accepted {
		t.Fatalf("expected steer accepted=true, got accepted=%v err=%v", accepted, err)
	}
	if err := host.Cancel(sess.SessionID); err != nil {
		t.Fatal(err)
	}
	var p1Out acpPromptResult
	if err := host.awaitCall(ctx, p1Ch, &p1Out); err != nil || p1Out.StopReason != "cancelled" {
		t.Fatalf("expected cancelled after Cancel, res=%+v err=%v", p1Out, err)
	}

	// 2. Close session while another prompt is in flight.
	s2, b2 := make(chan struct{}), make(chan struct{})
	startedCh.Store(&s2)
	blockCh.Store(&b2)

	p2Ch, err := host.StartPrompt(sess.SessionID, "slow-2")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s2:
	case <-time.After(5 * time.Second):
		t.Fatal("second slow prompt did not reach mock LLM")
	}

	if err := host.CloseSession(ctx, sess.SessionID); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	var p2Out acpPromptResult
	if err := host.awaitCall(ctx, p2Ch, &p2Out); err != nil || p2Out.StopReason != "cancelled" {
		t.Fatalf("expected cancelled on CloseSession, res=%+v err=%v", p2Out, err)
	}
	if _, err := host.Prompt(ctx, sess.SessionID, "after-close"); !isRPCErrorCode(err, -32002) {
		t.Fatalf("expected -32002 after CloseSession, got %v", err)
	}

	if err := host.Close(5 * time.Second); err != nil {
		t.Fatalf("host Close: %v", err)
	}
}

func TestACPIntegration_AxleExtensionsOptInEventsSuspendCompactFork(t *testing.T) {
	env := newACPTestEnv(t, func(_ context.Context, req chatReq) mockLLMResponse {
		if strings.Contains(req.systemText(), "rolling conversation checkpoint") {
			return mockLLMResponse{Text: "## Active Goal & Current State\n- Suspended write resumed and completed."}
		}
		user := req.lastUserText()
		if strings.Contains(user, "suspend-write") {
			if req.countRole("tool") == 0 {
				return mockLLMResponse{
					ToolCalls: []mockToolCall{{
						ID:   "tc-susp",
						Name: "write",
						Args: `{"path":"suspended.txt","content":"resumed ok"}`,
					}},
				}
			}
			return mockLLMResponse{Text: "Resumed and wrote suspended.txt."}
		}
		return mockLLMResponse{Text: "reply: " + user}
	})

	ctx, cancel := rpcCtx(t)
	defer cancel()

	host, rec := env.dialHost(nil)
	if _, err := host.Initialize(ctx, acpInitOptions{AxleEvents: true}); err != nil {
		t.Fatal(err)
	}
	sess, err := host.NewSession(ctx, env.workspace, map[string]any{
		"permissionMode": "supervised",
		"approvalMode":   "suspend",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Trigger suspend checkpoint and confirm opt-in _local.axle/session/event arrived.
	rec.reset()
	suspRes, err := host.Prompt(ctx, sess.SessionID, "suspend-write")
	if err != nil {
		t.Fatalf("Prompt suspend-write: %v", err)
	}
	if suspRes.Meta["local.axle/stopReason"] != "suspended" {
		t.Fatalf("expected suspended stopReason, got %+v", suspRes)
	}
	if _, rawEvents := rec.snapshot(); len(rawEvents) == 0 {
		t.Fatalf("expected _local.axle/session/event when opted in")
	}

	// 2. Inspect pending checkpoint and resume with approval.
	pend, err := host.Pending(ctx, sess.SessionID)
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	token, _ := pend.Pending["token"].(string)
	if token == "" {
		t.Fatalf("expected pending token, got %+v", pend)
	}
	resumed, err := host.ResumePending(ctx, sess.SessionID, token, true)
	if err != nil || resumed.StopReason != "end_turn" {
		t.Fatalf("ResumePending: res=%+v err=%v", resumed, err)
	}
	gotFile, err := os.ReadFile(filepath.Join(env.workspace, "suspended.txt"))
	if err != nil || string(gotFile) != "resumed ok" {
		t.Fatalf("suspended.txt = %q err=%v", string(gotFile), err)
	}

	// 3. Skills, compact, and fork extensions.
	skills, err := host.Skills(ctx, sess.SessionID)
	if err != nil || len(skills) != 1 {
		t.Fatalf("Skills: list=%+v err=%v", skills, err)
	}
	summary, err := host.Compact(ctx, sess.SessionID)
	if err != nil || strings.TrimSpace(summary) == "" {
		t.Fatalf("Compact: summary=%q err=%v", summary, err)
	}
	forked, err := host.Fork(ctx, sess.SessionID)
	if err != nil || forked.SessionID == "" || forked.SessionID == sess.SessionID {
		t.Fatalf("Fork: res=%+v err=%v", forked, err)
	}
	if _, err := host.ResumeSession(ctx, forked.SessionID, env.workspace, nil); err != nil {
		t.Fatalf("ResumeSession forked: %v", err)
	}
	if r, err := host.Prompt(ctx, forked.SessionID, "hello fork"); err != nil || r.StopReason != "end_turn" {
		t.Fatalf("Prompt forked: res=%+v err=%v", r, err)
	}

	if err := host.Close(5 * time.Second); err != nil {
		t.Fatalf("host Close: %v", err)
	}
}
