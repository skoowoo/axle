package llmprovider_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newMockClient(fn roundTripFunc) *http.Client {
	return &http.Client{Transport: fn}
}

func TestDeepSeekDialectAndStream(t *testing.T) {
	var captured map[string]any
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer ds-test-key" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &captured)

		sse := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"step 1\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":25,\"prompt_cache_hit_tokens\":80}}\n\n" +
			"data: [DONE]\n\n"

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})

	ds := llmprovider.NewDeepSeek(llmprovider.DeepSeekConfig{
		APIKey:     "ds-test-key",
		BaseURL:    "https://api.deepseek.test",
		HTTPClient: client,
	})

	stream, err := ds.Stream(context.Background(), runtime.ModelRequest{
		Model:     "deepseek-reasoner",
		MaxTokens: 2048,
		Reasoning: runtime.ReasoningHigh,
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}},
			{
				Role: runtime.RoleAssistant,
				Blocks: []runtime.ContentBlock{
					runtime.ThoughtBlock("prior thought"),
					{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"a.md"}`)}},
				},
			},
			{
				Role: runtime.RoleTool,
				Blocks: []runtime.ContentBlock{
					{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "c1", Name: "read", Content: "ok"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var thought, text string
	var usage runtime.Usage
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		switch ev.Type {
		case runtime.ModelEventThoughtDelta:
			thought += ev.Delta
		case runtime.ModelEventTextDelta:
			text += ev.Delta
		case runtime.ModelEventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
		}
	}

	if thought != "step 1" || text != "answer" {
		t.Fatalf("unexpected stream output: thought=%q text=%q", thought, text)
	}
	if usage.InputTokens != 100 || usage.OutputTokens != 25 || usage.CacheReadTokens != 80 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	if captured["reasoning_effort"] != "high" {
		t.Fatalf("expected deepseek reasoning_effort=high, got %v", captured["reasoning_effort"])
	}
	thinking, _ := captured["thinking"].(map[string]any)
	if thinking["type"] != "enabled" {
		t.Fatalf("expected deepseek thinking enabled, got %v", captured["thinking"])
	}
	if captured["max_tokens"] != float64(2048) {
		t.Fatalf("expected max_tokens=2048, got %v", captured["max_tokens"])
	}
	msgs, _ := captured["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("unexpected messages: %v", captured["messages"])
	}
	assist, _ := msgs[1].(map[string]any)
	if assist["reasoning_content"] != "prior thought" {
		t.Fatalf("expected reasoning_content echoed on assistant tool turn, got %v", assist["reasoning_content"])
	}
}

func TestDeepSeekThinkTagsLeakedIntoContent(t *testing.T) {
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		sse := "data: {\"choices\":[{\"delta\":{\"content\":\"<think>plan the greeting</think>\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"Hello!\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})
	ds := llmprovider.NewDeepSeek(llmprovider.DeepSeekConfig{
		APIKey:     "ds-test-key",
		BaseURL:    "https://api.deepseek.test",
		HTTPClient: client,
	})
	stream, err := ds.Stream(context.Background(), runtime.ModelRequest{
		Model:    "deepseek-flash",
		Messages: []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hello")}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var thought, text string
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		switch ev.Type {
		case runtime.ModelEventThoughtDelta:
			thought += ev.Delta
		case runtime.ModelEventTextDelta:
			text += ev.Delta
		}
	}
	if thought != "plan the greeting" || text != "Hello!" {
		t.Fatalf("leaked think tags: thought=%q text=%q", thought, text)
	}
}

func TestAPIErrorClassification(t *testing.T) {
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		switch r.Header.Get("X-Case") {
		case "rate":
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(`{"error":"rate limit exceeded"}`))}, nil
		case "ctx":
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":"maximum context length exceeded"}`))}, nil
		default:
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"error":"invalid api key"}`))}, nil
		}
	})

	makeProv := func(caseName string) *llmprovider.HTTPProvider {
		return llmprovider.NewHTTPProvider(llmprovider.HTTPConfig{
			ID:         "test",
			BaseURL:    "https://api.example.test",
			Headers:    map[string]string{"X-Case": caseName},
			Codec:      llmprovider.OpenAICodec{Dialect: llmprovider.DialectCompat},
			HTTPClient: client,
		})
	}

	_, err := makeProv("rate").Stream(context.Background(), runtime.ModelRequest{Model: "m"})
	if !isErrKind(err, runtime.ErrKindRateLimit) {
		t.Fatalf("expected ErrKindRateLimit, got %v", err)
	}
	var ae *llmprovider.APIError
	if !errors.As(err, &ae) || !ae.Retryable() {
		t.Fatalf("expected retryable APIError, got %v", err)
	}

	_, err = makeProv("ctx").Stream(context.Background(), runtime.ModelRequest{Model: "m"})
	if !isErrKind(err, runtime.ErrKindContextOverflow) {
		t.Fatalf("expected ErrKindContextOverflow, got %v", err)
	}

	_, err = makeProv("auth").Stream(context.Background(), runtime.ModelRequest{Model: "m"})
	if !isErrKind(err, runtime.ErrKindAuth) {
		t.Fatalf("expected ErrKindAuth, got %v", err)
	}
}

func TestGeminiUsageIsIncrementalAndKeepsSignature(t *testing.T) {
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		sse := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"think\",\"thought\":true,\"thoughtSignature\":\"sig-1\"}]}}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2,\"thoughtsTokenCount\":3}}\n\n" +
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"read\",\"args\":{\"path\":\"a.md\"}},\"thoughtSignature\":\"sig-2\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":4,\"thoughtsTokenCount\":3}}\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})
	g := llmprovider.NewGemini(llmprovider.GeminiConfig{APIKey: "k", BaseURL: "https://gemini.test", HTTPClient: client})
	stream, err := g.Stream(context.Background(), runtime.ModelRequest{Model: "gemini-2.5-flash"})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var usage runtime.Usage
	var sig string
	var sawTool bool
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ev.Type == runtime.ModelEventUsage && ev.Usage != nil {
			usage.Add(*ev.Usage)
		}
		if ev.Type == runtime.ModelEventToolCall {
			sawTool = true
			sig = ev.Signature
		}
	}
	if usage.InputTokens != 10 || usage.OutputTokens != 7 {
		t.Fatalf("expected incremental usage 10/7, got %+v", usage)
	}
	if !sawTool || sig != "sig-2" {
		t.Fatalf("expected tool signature sig-2, got tool=%v sig=%q", sawTool, sig)
	}
}

func TestGeminiEncodeReplaysThoughtSignature(t *testing.T) {
	enc, err := llmprovider.GeminiCodec{}.EncodeRequest(runtime.ModelRequest{
		Model: "gemini-2.5-flash",
		Messages: []runtime.Message{
			{
				Role: runtime.RoleAssistant,
				Blocks: []runtime.ContentBlock{
					{Type: runtime.BlockThought, Thought: "plan", Signature: "sig-think"},
					{Type: runtime.BlockToolCall, Signature: "sig-tool", ToolCall: &runtime.ToolCall{
						ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"a.md"}`),
					}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	body := string(enc.Body)
	if !strings.Contains(body, `"thoughtSignature":"sig-think"`) || !strings.Contains(body, `"thoughtSignature":"sig-tool"`) {
		t.Fatalf("expected thought signatures in request, got %s", body)
	}
}

func TestRouterAliasAndLookup(t *testing.T) {
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/models" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(`{
					"data": [
						{"id": "deepseek-chat"},
						{"id": "deepseek-reasoner"},
						{"id": "deepseek-v3.2-exp"}
					]
				}`)),
			}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	r := llmprovider.NewRouter("deepseek", llmprovider.NewDeepSeek(llmprovider.DeepSeekConfig{
		APIKey:     "k",
		BaseURL:    "https://api.deepseek.test",
		HTTPClient: client,
	}))
	r.Alias("r1", "deepseek/deepseek-reasoner")

	p, model, err := r.Resolve("r1")
	if err != nil || p.ID() != "deepseek" || model != "deepseek-reasoner" {
		t.Fatalf("unexpected resolve: p=%v model=%q err=%v", p, model, err)
	}
	models, err := r.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	ids := map[string]runtime.ModelInfo{}
	for _, m := range models {
		ids[m.ID] = m
	}
	for _, id := range []string{"deepseek/deepseek-chat", "deepseek/deepseek-reasoner", "deepseek/deepseek-v3.2-exp", "deepseek/deepseek-flash", "deepseek/deepseek-v4-pro"} {
		if _, ok := ids[id]; !ok {
			t.Fatalf("expected merged model %s, got %+v", id, models)
		}
	}
	info, ok := r.LookupModel(context.Background(), "deepseek/deepseek-reasoner")
	if !ok || info.ContextWindow != 128_000 || !info.Reasoning {
		t.Fatalf("expected merged metadata on live model, got: %+v ok=%v", info, ok)
	}
	flash, ok := r.LookupModel(context.Background(), "deepseek/deepseek-flash")
	if !ok || flash.ContextWindow != 1_000_000 {
		t.Fatalf("expected preset flash to remain lookupable, got: %+v ok=%v", flash, ok)
	}
}

func TestAnthropicUsageNormalizationAndMultimodalToolResult(t *testing.T) {
	var captured map[string]any
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &captured)

		sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":200,\"cache_read_input_tokens\":800,\"cache_creation_input_tokens\":100,\"output_tokens\":2}}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":25}}\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})

	ant := llmprovider.NewAnthropic(llmprovider.AnthropicConfig{APIKey: "ant-key", BaseURL: "https://ant.test", HTTPClient: client})
	stream, err := ant.Stream(context.Background(), runtime.ModelRequest{
		Model: "claude-sonnet-4-5",
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("summary")}},
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("follow up")}},
			{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{
				// Gemini signature must NOT be replayed to Anthropic.
				{Type: runtime.BlockThought, Thought: "gem", Signature: "gem-sig", SignatureProvider: "google"},
				{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "t1", Name: "shot", Input: json.RawMessage(`{}`)}},
			}},
			{Role: runtime.RoleTool, Blocks: []runtime.ContentBlock{
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{
					ToolCallID: "t1",
					Name:       "shot",
					Content:    "[image]",
					Blocks: []runtime.ContentBlock{
						runtime.TextBlock("screenshot"),
						runtime.ImageBase64Block("image/png", "iVBORw0="),
					},
				}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var usage runtime.Usage
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ev.Type == runtime.ModelEventUsage && ev.Usage != nil {
			usage.Add(*ev.Usage)
		}
	}

	// InputTokens normalized to 200 + 800 + 100 = 1100; OutputTokens incremental = 25 (NOT 2 + 25 = 27!).
	if usage.InputTokens != 1100 || usage.CacheReadTokens != 800 || usage.CacheWriteTokens != 100 || usage.OutputTokens != 25 {
		t.Fatalf("unexpected normalized anthropic usage: %+v", usage)
	}
	if usage.Total() != 1125 {
		t.Fatalf("expected Total()=1125 without double-counting cache, got %d", usage.Total())
	}

	// Verify consecutive user messages were merged, Gemini signature skipped, and tool_result has image block.
	msgs, _ := captured["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 merged alternating messages (user, assistant, user/tool), got %d: %v", len(msgs), msgs)
	}
	rawBody, _ := json.Marshal(captured)
	if strings.Contains(string(rawBody), "gem-sig") {
		t.Fatalf("cross-provider gemini signature leaked to anthropic: %s", string(rawBody))
	}
	if !strings.Contains(string(rawBody), `"media_type":"image/png"`) {
		t.Fatalf("expected multimodal image block in anthropic tool_result: %s", string(rawBody))
	}
}

func TestGeminiHeaderAuthSchemaSanitizationAndResponseFormat(t *testing.T) {
	var seenHeader, seenQuery string
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		seenHeader = r.Header.Get("x-goog-api-key")
		seenQuery = r.URL.RawQuery
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"{}\"}]},\"finishReason\":\"STOP\"}]}\n\n")),
		}, nil
	})

	g := llmprovider.NewGemini(llmprovider.GeminiConfig{APIKey: "secret-gem-key", BaseURL: "https://gem.test", HTTPClient: client})
	stream, err := g.Stream(context.Background(), runtime.ModelRequest{
		Model: "gemini-2.5-flash",
		ResponseFormat: &runtime.ResponseFormat{
			Name:   "result",
			Schema: json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"ok":{"type":"boolean"}}}`),
		},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	_ = stream.Close()

	if seenHeader != "secret-gem-key" || strings.Contains(seenQuery, "secret-gem-key") {
		t.Fatalf("expected API key in header only, header=%q query=%q", seenHeader, seenQuery)
	}

	enc, err := llmprovider.GeminiCodec{}.EncodeRequest(runtime.ModelRequest{
		Model: "gemini-2.5-flash",
		ResponseFormat: &runtime.ResponseFormat{
			Name:   "result",
			Schema: json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"ok":{"type":"boolean"}}}`),
		},
	})
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	body := string(enc.Body)
	if strings.Contains(body, `"$schema"`) || strings.Contains(body, `"additionalProperties"`) {
		t.Fatalf("expected unsupported schema keywords stripped for Gemini: %s", body)
	}
	if !strings.Contains(body, `"responseMimeType":"application/json"`) || !strings.Contains(body, `"responseSchema"`) {
		t.Fatalf("expected Gemini responseMimeType/responseSchema: %s", body)
	}
}

func TestLookupPresetModelMakesZeroNetworkCalls(t *testing.T) {
	called := false
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("network should not be called")
	})
	r := llmprovider.NewRouter("anthropic", llmprovider.NewAnthropic(llmprovider.AnthropicConfig{
		APIKey:     "k",
		HTTPClient: client,
	}))
	info, ok := r.LookupPresetModel("anthropic/claude-sonnet-4-5")
	if !ok || info.ContextWindow != 200_000 {
		t.Fatalf("LookupPresetModel = %+v, ok=%v", info, ok)
	}
	if called {
		t.Fatal("LookupPresetModel unexpectedly made an HTTP request")
	}
}

func TestAnthropicMessageCacheBreakpointSkipsEphemeralReminder(t *testing.T) {
	codec := llmprovider.AnthropicCodec{}
	enc, err := codec.EncodeRequest(runtime.ModelRequest{
		Model:  "claude-sonnet-4-5",
		System: runtime.SystemPrompt{StaticPrefix: "Stable instructions"},
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("turn 1")}},
			{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{
				{Type: runtime.BlockThought, Thought: "hmm", Signature: "sig-1", SignatureProvider: "anthropic"},
				{Type: runtime.BlockToolCall, ToolCall: &runtime.ToolCall{ID: "tc1", Name: "read", Input: json.RawMessage(`{}`)}},
			}},
			{Role: runtime.RoleTool, Blocks: []runtime.ContentBlock{
				{Type: runtime.BlockToolResult, ToolResult: &runtime.ToolResult{ToolCallID: "tc1", Name: "read", Content: "file body"}},
			}},
			{
				Role:      runtime.RoleUser,
				Blocks:    []runtime.ContentBlock{runtime.TextBlock("<system-reminder>\ndynamic memory\n</system-reminder>")},
				Ephemeral: true,
			},
		},
	})
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}

	var payload struct {
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(enc.Body, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if len(payload.Messages) != 3 {
		t.Fatalf("expected 3 merged messages (user, assistant, user[tool_result+reminder]), got %d", len(payload.Messages))
	}
	lastContent := payload.Messages[2].Content
	if len(lastContent) != 2 {
		t.Fatalf("expected 2 blocks in final user message, got %+v", lastContent)
	}
	// cache_control MUST be on tool_result (block 0), NOT on the ephemeral <system-reminder> (block 1)!
	if lastContent[0]["cache_control"] == nil {
		t.Fatalf("expected cache_control on last persisted block (tool_result), got %+v", lastContent[0])
	}
	if lastContent[1]["cache_control"] != nil {
		t.Fatalf("ephemeral <system-reminder> must not carry cache_control, got %+v", lastContent[1])
	}
}

func TestOpenCodeGoHeadersEndpointsAndModels(t *testing.T) {
	var seenAuth, seenUA, seenSession, seenChatPath, seenModelsPath string
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			seenModelsPath = r.URL.Path
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(`{
					"data": [
						{
							"id": "glm-5.3",
							"name": "GLM 5.3 Live",
							"type": "chat",
							"reasoning": true,
							"limit": {"context": 1000000, "output": 65536},
							"modalities": {"input": ["text", "image"], "output": ["text"]}
						},
						{
							"id": "embed-v1",
							"name": "Embed V1",
							"type": "embedding",
							"limit": {"context": 8192}
						}
					]
				}`)),
			}, nil
		}
		seenChatPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		seenUA = r.Header.Get("User-Agent")
		seenSession = r.Header.Get("x-opencode-session")
		sse := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"plan\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":10}}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})

	// Passing the OpenAI-prefixed base URL should normalize so /v1/models and /openai/v1/chat/completions both work.
	p := llmprovider.NewOpenCodeGo(llmprovider.OpenCodeGoConfig{
		APIKey:     "oc-key",
		BaseURL:    "https://opencode.test/inference/go/openai/v1",
		UserAgent:  "axle/1.2.3",
		HTTPClient: client,
	})

	stream, err := p.Stream(context.Background(), runtime.ModelRequest{
		SessionID: "abc123",
		Model:     "glm-5.3",
		Messages:  []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var thought, text string
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		switch ev.Type {
		case runtime.ModelEventThoughtDelta:
			thought += ev.Delta
		case runtime.ModelEventTextDelta:
			text += ev.Delta
		}
	}
	_ = stream.Close()

	if thought != "plan" || text != "done" {
		t.Fatalf("unexpected stream output: thought=%q text=%q", thought, text)
	}
	if seenChatPath != "/inference/go/openai/v1/chat/completions" {
		t.Fatalf("chat path = %q", seenChatPath)
	}
	if seenAuth != "Bearer oc-key" {
		t.Fatalf("auth = %q", seenAuth)
	}
	if seenUA != "axle/1.2.3" {
		t.Fatalf("user-agent = %q", seenUA)
	}
	if seenSession != "ses_abc123" {
		t.Fatalf("x-opencode-session = %q, want ses_abc123", seenSession)
	}

	// Already-prefixed SessionID must not be double-prefixed.
	stream2, err := p.Stream(context.Background(), runtime.ModelRequest{
		SessionID: "ses_already",
		Model:     "glm-5.3",
		Messages:  []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
	})
	if err != nil {
		t.Fatalf("Stream 2: %v", err)
	}
	_ = stream2.Close()
	if seenSession != "ses_already" {
		t.Fatalf("x-opencode-session = %q, want ses_already", seenSession)
	}

	// Empty SessionID still gets a valid ses_ header.
	stream3, err := p.Stream(context.Background(), runtime.ModelRequest{
		Model:    "glm-5.3",
		Messages: []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
	})
	if err != nil {
		t.Fatalf("Stream 3: %v", err)
	}
	_ = stream3.Close()
	if !strings.HasPrefix(seenSession, "ses_") || len(seenSession) <= 4 {
		t.Fatalf("expected fallback ses_ header, got %q", seenSession)
	}

	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if seenModelsPath != "/inference/go/v1/models" {
		t.Fatalf("models path = %q", seenModelsPath)
	}
	byID := map[string]runtime.ModelInfo{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if _, hasEmbed := byID["embed-v1"]; hasEmbed {
		t.Fatalf("non-chat embedding model should be filtered out: %+v", models)
	}
	glm, ok := byID["glm-5.3"]
	if !ok || glm.Label != "GLM 5.3 Live" || glm.ContextWindow != 1_000_000 || !glm.Vision || !glm.Reasoning {
		t.Fatalf("unexpected decoded model metadata: %+v ok=%v", glm, ok)
	}
}

func TestOpenCodeGoLegacyV1BaseURL(t *testing.T) {
	var chatPath, modelsPath string
	client := newMockClient(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			modelsPath = r.URL.Path
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"kimi-k3"}]}`)),
			}, nil
		}
		chatPath = r.URL.Path
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})
	p := llmprovider.NewOpenCodeGo(llmprovider.OpenCodeGoConfig{
		APIKey:     "oc-key",
		BaseURL:    "https://opencode.test/zen/go/v1",
		HTTPClient: client,
	})
	stream, err := p.Stream(context.Background(), runtime.ModelRequest{SessionID: "s1", Model: "kimi-k3"})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	_ = stream.Close()
	if _, err := p.ListModels(context.Background()); err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if chatPath != "/zen/go/v1/chat/completions" || modelsPath != "/zen/go/v1/models" {
		t.Fatalf("unexpected legacy paths: chat=%q models=%q", chatPath, modelsPath)
	}
}

func TestOpenAICodecToolCallsSameIndexDistinctIDs(t *testing.T) {
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		sse := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}]}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_2\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"b.go\\\"}\"}}]}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})

	p := llmprovider.NewOpenAICompat(llmprovider.OpenAICompatConfig{
		BaseURL:    "https://compat.test/v1",
		HTTPClient: client,
	})
	stream, err := p.Stream(context.Background(), runtime.ModelRequest{
		Model:    "local-model",
		Messages: []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var calls []*runtime.ToolCall
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ev.Type == runtime.ModelEventToolCall && ev.ToolCall != nil {
			calls = append(calls, ev.ToolCall)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 separate tool calls, got %d: %+v", len(calls), calls)
	}
	if calls[0].ID != "call_1" || string(calls[0].Input) != `{"path":"a.go"}` {
		t.Fatalf("unexpected call 0: %+v input=%s", calls[0], calls[0].Input)
	}
	if calls[1].ID != "call_2" || string(calls[1].Input) != `{"path":"b.go"}` {
		t.Fatalf("unexpected call 1: %+v input=%s", calls[1], calls[1].Input)
	}
}

func TestAnthropicStructuredOutputResponseFormat(t *testing.T) {
	enc, err := (llmprovider.AnthropicCodec{}).EncodeRequest(runtime.ModelRequest{
		Model: "claude-sonnet-4-5",
		Messages: []runtime.Message{
			{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("extract")}},
		},
		ResponseFormat: &runtime.ResponseFormat{
			Name:   "contact",
			Strict: true,
			Schema: json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"name":{"type":"string"},"meta":{"type":"object","properties":{"id":{"type":"integer"}}}}}`),
		},
	})
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	var payload struct {
		OutputConfig struct {
			Format struct {
				Type   string         `json:"type"`
				Schema map[string]any `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(enc.Body, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.OutputConfig.Format.Type != "json_schema" {
		t.Fatalf("output_config.format.type = %q, want json_schema", payload.OutputConfig.Format.Type)
	}
	schema := payload.OutputConfig.Format.Schema
	if _, hasDollarSchema := schema["$schema"]; hasDollarSchema {
		t.Fatalf("expected $schema stripped: %+v", schema)
	}
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("expected root additionalProperties=false, got %+v", schema)
	}
	props := schema["properties"].(map[string]any)
	meta := props["meta"].(map[string]any)
	if ap, ok := meta["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("expected nested object additionalProperties=false, got %+v", meta)
	}
}

func TestRouterListModelsReportSurfacesErrorsWithPresetFallback(t *testing.T) {
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid api key"}`)),
		}, nil
	})
	r := llmprovider.BuildRouter(llmprovider.RouterConfig{
		HTTPClient: client,
		DeepSeek:   llmprovider.EndpointConfig{APIKey: "bad-key", BaseURL: "https://ds.test"},
	})
	models, errs := r.ListModelsReport(context.Background())
	if len(models) == 0 {
		t.Fatal("expected static preset models as fallback on live fetch error")
	}
	err, ok := errs["deepseek"]
	if !ok || !isErrKind(err, runtime.ErrKindAuth) {
		t.Fatalf("expected ErrKindAuth in ListModelsReport errs, got %+v", errs)
	}
	// ListModels remains graceful for callers like TUI startup.
	fallbackOnly, lerr := r.ListModels(context.Background())
	if lerr != nil || len(fallbackOnly) != len(models) {
		t.Fatalf("ListModels = %d, %v", len(fallbackOnly), lerr)
	}
}

func TestPresetContextWindowsAndCompatFallback(t *testing.T) {
	r := llmprovider.BuildRouter(llmprovider.RouterConfig{
		OpenAI:     llmprovider.EndpointConfig{APIKey: "k1"},
		OpenCodeGo: llmprovider.EndpointConfig{APIKey: "k2"},
		Compat:     llmprovider.EndpointConfig{BaseURL: "https://gw.test/v1"},
	})

	cases := []struct {
		spec string
		want int
	}{
		{"openai/gpt-5", 400_000},
		{"openai/gpt-5-mini", 400_000},
		{"opencode-go/deepseek-v4.1-flash", 1_000_000},
		{"opencode-go/muse-ember-1.1", 1_000_000},
		{"opencode-go/minimax-m3", 1_000_000},
		{"compat/deepseek-flash", 1_000_000},
		{"deepseek/deepseek-flash", 1_000_000}, // unregistered provider still falls back statically
	}
	for _, tc := range cases {
		info, ok := r.LookupPresetModel(tc.spec)
		if !ok || info.ContextWindow != tc.want {
			t.Fatalf("LookupPresetModel(%q) = %+v (ok=%v), want ContextWindow=%d", tc.spec, info, ok, tc.want)
		}
	}
}

func TestOpenAICodecDecodeListModelsParsesContextWindow(t *testing.T) {
	body := []byte(`{"data":[
		{"id":"m1","context_length":1000000},
		{"id":"m2","context_window":400000},
		{"id":"m3","max_model_len":262144},
		{"id":"m4","limit":{"context":512000}}
	]}`)
	models, err := (llmprovider.OpenAICodec{}).DecodeListModels(body)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		"m1": 1_000_000,
		"m2": 400_000,
		"m3": 262_144,
		"m4": 512_000,
	}
	for _, m := range models {
		if m.ContextWindow != want[m.ID] {
			t.Fatalf("model %s ContextWindow = %d, want %d", m.ID, m.ContextWindow, want[m.ID])
		}
	}
}

func TestProviderErrorClassificationAndStreamErrors(t *testing.T) {
	// 1. HTTP 400 context overflow variants across OpenAI, Gemini, and DeepSeek + HTTP 408 retryable + UTF-8 truncation.
	overflowBodies := []string{
		`{"error":{"code":"context_length_exceeded","message":"Your input exceeds the context window"}}`,
		`{"error":{"message":"The input token count exceeds the maximum number of tokens allowed"}}`,
		`{"error":{"message":"input is too long for this model"}}`,
	}
	for _, body := range overflowBodies {
		p := llmprovider.NewOpenAI(llmprovider.OpenAIConfig{
			APIKey:  "k",
			BaseURL: "https://api.test",
			HTTPClient: newMockClient(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(body))}, nil
			}),
		})
		_, err := p.Stream(context.Background(), runtime.ModelRequest{Model: "gpt-5"})
		if !isErrKind(err, runtime.ErrKindContextOverflow) {
			t.Fatalf("expected ErrKindContextOverflow for %q, got %v", body, err)
		}
	}

	cjkBody := strings.Repeat("中文错误信息", 120)
	p408 := llmprovider.NewOpenAI(llmprovider.OpenAIConfig{
		APIKey:  "k",
		BaseURL: "https://api.test",
		HTTPClient: newMockClient(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusRequestTimeout, Body: io.NopCloser(strings.NewReader(cjkBody))}, nil
		}),
	})
	_, err := p408.Stream(context.Background(), runtime.ModelRequest{Model: "gpt-5"})
	if !isErrKind(err, runtime.ErrKindNetwork) {
		t.Fatalf("expected HTTP 408 to classify as ErrKindNetwork, got %v", err)
	}
	if !utf8.ValidString(err.Error()) {
		t.Fatalf("truncated error message contains invalid UTF-8: %q", err.Error())
	}

	// 2. In-band SSE error frames on OpenAI, Gemini, and Anthropic must surface classified *APIError (not silent EOF).
	openaiSSE := "data: {\"error\":{\"message\":\"upstream overloaded\",\"type\":\"server_error\",\"code\":503}}\n\n"
	sOpenAI := (llmprovider.OpenAICodec{}).DecodeStream(io.NopCloser(strings.NewReader(openaiSSE)))
	if _, serr := sOpenAI.Next(); !isErrKind(serr, runtime.ErrKindServer) {
		t.Fatalf("expected OpenAI SSE error classified as ErrKindServer, got %v", serr)
	}

	geminiSSE := "data: {\"error\":{\"code\":429,\"message\":\"Quota exceeded\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n"
	sGemini := (llmprovider.GeminiCodec{}).DecodeStream(io.NopCloser(strings.NewReader(geminiSSE)))
	if _, serr := sGemini.Next(); !isErrKind(serr, runtime.ErrKindRateLimit) {
		t.Fatalf("expected Gemini SSE error classified as ErrKindRateLimit, got %v", serr)
	}

	anthSSE := "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
	sAnth := (llmprovider.AnthropicCodec{}).DecodeStream(io.NopCloser(strings.NewReader(anthSSE)))
	if _, serr := sAnth.Next(); !isErrKind(serr, runtime.ErrKindServer) {
		t.Fatalf("expected Anthropic SSE error classified as ErrKindServer, got %v", serr)
	}
}

func TestProviderNullToolSchemaAndGeminiMonotonicUsage(t *testing.T) {
	req := runtime.ModelRequest{
		Model: "test-model",
		Tools: []runtime.ToolSpec{{
			Name:        "ping",
			Description: "zero-arg ping",
			InputSchema: json.RawMessage("null"),
		}},
		Messages: []runtime.Message{{
			Role: runtime.RoleAssistant,
			Blocks: []runtime.ContentBlock{{
				Type: runtime.BlockToolCall,
				ToolCall: &runtime.ToolCall{
					ID:    "tc1",
					Name:  "ping",
					Input: json.RawMessage("null"),
				},
			}},
		}},
	}

	encOAI, err := (llmprovider.OpenAICodec{}).EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encOAI.Body), `"parameters":null`) {
		t.Fatalf("OpenAI codec emitted null tool parameters: %s", string(encOAI.Body))
	}

	encAnth, err := (llmprovider.AnthropicCodec{}).EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encAnth.Body), `"input_schema":null`) || strings.Contains(string(encAnth.Body), `"input":null`) {
		t.Fatalf("Anthropic codec emitted null schema or input: %s", string(encAnth.Body))
	}

	encGem, err := (llmprovider.GeminiCodec{}).EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encGem.Body), `"args":null`) {
		t.Fatalf("Gemini codec emitted null functionCall args: %s", string(encGem.Body))
	}

	// Gemini usage watermarks must never double-count when cachedContentTokenCount drops on final chunk.
	gemSSE := strings.Join([]string{
		`data: {"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10,"cachedContentTokenCount":80}}`,
		"",
		`data: {"candidates":[{"content":{"parts":[{"text":"!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":25,"cachedContentTokenCount":0}}`,
		"",
	}, "\n")
	stream := (llmprovider.GeminiCodec{}).DecodeStream(io.NopCloser(strings.NewReader(gemSSE)))
	var total runtime.Usage
	for {
		ev, serr := stream.Next()
		if serr == io.EOF {
			break
		}
		if serr != nil {
			t.Fatal(serr)
		}
		if ev.Type == runtime.ModelEventUsage && ev.Usage != nil {
			total.Add(*ev.Usage)
		}
	}
	if total.InputTokens != 100 || total.OutputTokens != 25 || total.CacheReadTokens != 80 {
		t.Fatalf("Gemini usage double-counted or wrong: %+v (want in=100 out=25 cacheRead=80)", total)
	}
}

func TestRouterReloadPreservesPoolAliasesAndClassifiesErrors(t *testing.T) {
	// 1. All built-in providers expose human-friendly Labels.
	for _, bp := range llmprovider.BuiltinProviders() {
		if strings.TrimSpace(bp.Label) == "" {
			t.Fatalf("builtin provider %q missing Label", bp.ID)
		}
	}

	// 2. Router.Reload hot-swaps credentials while preserving shared HTTP client & aliases.
	var seenAuth []string
	sharedClient := newMockClient(func(req *http.Request) (*http.Response, error) {
		seenAuth = append(seenAuth, req.Header.Get("Authorization"))
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"deepseek-flash"}]}`)),
		}, nil
	})
	r := llmprovider.BuildRouter(llmprovider.RouterConfig{
		HTTPClient: sharedClient,
		DeepSeek:   llmprovider.EndpointConfig{APIKey: "k-old", BaseURL: "https://ds.test"},
	})
	r.Alias("fast", "deepseek/deepseek-flash")

	if _, errs := r.ListModelsReport(context.Background()); len(errs) != 0 {
		t.Fatalf("initial ListModelsReport errs: %+v", errs)
	}
	r.Reload(llmprovider.RouterConfig{
		DeepSeek: llmprovider.EndpointConfig{APIKey: "k-new", BaseURL: "https://ds.test"},
	})
	if _, errs := r.ListModelsReport(context.Background()); len(errs) != 0 {
		t.Fatalf("reloaded ListModelsReport errs: %+v", errs)
	}
	if _, model, err := r.Resolve("fast"); err != nil || model != "deepseek-flash" {
		t.Fatalf("alias lost after Reload: model=%q err=%v", model, err)
	}
	if len(seenAuth) != 2 || seenAuth[0] != "Bearer k-old" || seenAuth[1] != "Bearer k-new" {
		t.Fatalf("expected shared HTTP client reused across Reload with updated keys, got %v", seenAuth)
	}

	// 3. *llmprovider.APIError satisfies runtime.ClassifiedError cleanly.
	authErr := &llmprovider.APIError{Provider: "openai", StatusCode: 401, Kind: runtime.ErrKindAuth, Message: "bad key"}
	kind, retryable := runtime.ClassifyError(authErr)
	if kind != runtime.ErrKindAuth || retryable {
		t.Fatalf("ClassifyError(auth) = (%q, %v), want (auth, false)", kind, retryable)
	}
	rlErr := &llmprovider.APIError{Provider: "openai", StatusCode: 429, Kind: runtime.ErrKindRateLimit, Message: "slow down"}
	kind, retryable = runtime.ClassifyError(rlErr)
	if kind != runtime.ErrKindRateLimit || !retryable {
		t.Fatalf("ClassifyError(rate_limit) = (%q, %v), want (rate_limit, true)", kind, retryable)
	}
}

func TestNormalizedReasoningCodecs(t *testing.T) {
	baseReq := func(r runtime.ReasoningEffort) runtime.ModelRequest {
		return runtime.ModelRequest{
			Model:     "test-model",
			Reasoning: r,
			Messages:  []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
		}
	}

	// OpenAI dialect
	oaiWant := map[runtime.ReasoningEffort]string{
		runtime.ReasoningNone:   "none",
		runtime.ReasoningLow:    "low",
		runtime.ReasoningMedium: "medium",
		runtime.ReasoningHigh:   "high",
		runtime.ReasoningMax:    "high",
	}
	for lv, want := range oaiWant {
		enc, err := (llmprovider.OpenAICodec{Dialect: llmprovider.DialectOpenAI}).EncodeRequest(baseReq(lv))
		if err != nil {
			t.Fatalf("OpenAI %s: %v", lv, err)
		}
		var body map[string]any
		if err := json.Unmarshal(enc.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body["reasoning_effort"] != want {
			t.Fatalf("OpenAI(%s) reasoning_effort = %v, want %q", lv, body["reasoning_effort"], want)
		}
	}

	// DeepSeek dialect
	dsWant := map[runtime.ReasoningEffort]struct {
		effort   string
		thinking string
	}{
		runtime.ReasoningNone:   {"none", "disabled"},
		runtime.ReasoningLow:    {"low", "enabled"},
		runtime.ReasoningMedium: {"high", "enabled"},
		runtime.ReasoningHigh:   {"high", "enabled"},
		runtime.ReasoningMax:    {"max", "enabled"},
	}
	for lv, want := range dsWant {
		enc, err := (llmprovider.OpenAICodec{Dialect: llmprovider.DialectDeepSeek}).EncodeRequest(baseReq(lv))
		if err != nil {
			t.Fatalf("DeepSeek %s: %v", lv, err)
		}
		var body map[string]any
		if err := json.Unmarshal(enc.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body["reasoning_effort"] != want.effort {
			t.Fatalf("DeepSeek(%s) reasoning_effort = %v, want %q", lv, body["reasoning_effort"], want.effort)
		}
		thinking, _ := body["thinking"].(map[string]any)
		if thinking["type"] != want.thinking {
			t.Fatalf("DeepSeek(%s) thinking.type = %v, want %q", lv, thinking["type"], want.thinking)
		}
	}

	// Anthropic codec
	anthWant := map[runtime.ReasoningEffort]float64{
		runtime.ReasoningNone:   0,
		runtime.ReasoningLow:    2048,
		runtime.ReasoningMedium: 4096,
		runtime.ReasoningHigh:   8192,
		runtime.ReasoningMax:    16384,
	}
	for lv, wantBudget := range anthWant {
		enc, err := (llmprovider.AnthropicCodec{}).EncodeRequest(baseReq(lv))
		if err != nil {
			t.Fatalf("Anthropic %s: %v", lv, err)
		}
		var body map[string]any
		if err := json.Unmarshal(enc.Body, &body); err != nil {
			t.Fatal(err)
		}
		thinking, hasThinking := body["thinking"].(map[string]any)
		if wantBudget == 0 {
			if hasThinking {
				t.Fatalf("Anthropic(%s) expected no thinking block, got %v", lv, thinking)
			}
			continue
		}
		if !hasThinking || thinking["budget_tokens"] != wantBudget {
			t.Fatalf("Anthropic(%s) thinking = %v, want budget_tokens=%v", lv, thinking, wantBudget)
		}
	}

	// Gemini codec
	gemWant := map[runtime.ReasoningEffort]struct {
		budget  float64
		include bool
	}{
		runtime.ReasoningNone:   {0, false},
		runtime.ReasoningLow:    {2048, true},
		runtime.ReasoningMedium: {4096, true},
		runtime.ReasoningHigh:   {8192, true},
		runtime.ReasoningMax:    {16384, true},
	}
	for lv, want := range gemWant {
		enc, err := (llmprovider.GeminiCodec{}).EncodeRequest(baseReq(lv))
		if err != nil {
			t.Fatalf("Gemini %s: %v", lv, err)
		}
		var body map[string]any
		if err := json.Unmarshal(enc.Body, &body); err != nil {
			t.Fatal(err)
		}
		genCfg, _ := body["generationConfig"].(map[string]any)
		tc, _ := genCfg["thinkingConfig"].(map[string]any)
		if tc["thinkingBudget"] != want.budget || tc["includeThoughts"] != want.include {
			t.Fatalf("Gemini(%s) thinkingConfig = %v, want budget=%v include=%v", lv, tc, want.budget, want.include)
		}
	}
}

func TestRouterSlashModelRoundTripAliasAndProviderID(t *testing.T) {
	ctx := context.Background()
	compat := llmprovider.NewOpenAICompat(llmprovider.OpenAICompatConfig{
		ProviderID: "compat",
		BaseURL:    "http://127.0.0.1:1",
		Models: []runtime.ModelInfo{
			{ID: "meta-llama/Llama-3.3-70B", Label: "Llama 3.3"},
		},
	})
	anth := llmprovider.NewAnthropic(llmprovider.AnthropicConfig{APIKey: "k"})
	r := llmprovider.NewRouter("compat", compat, anth)
	r.Alias("fast", "anthropic/claude-haiku-4-5")
	r.Alias("default", "anthropic/claude-sonnet-4-6")

	models, _ := r.ListModelsReport(ctx)
	foundSlash := false
	for _, m := range models {
		if m.ID == "compat/meta-llama/Llama-3.3-70B" {
			foundSlash = true
			p, modelID, err := r.Resolve(m.ID)
			if err != nil || p.ID() != "compat" || modelID != "meta-llama/Llama-3.3-70B" {
				t.Fatalf("slash model round-trip failed: p=%v model=%q err=%v", p, modelID, err)
			}
		}
	}
	if !foundSlash {
		t.Fatalf("expected compat/meta-llama/Llama-3.3-70B in ListModelsReport, got %+v", models)
	}

	if p, _, err := r.Resolve("fast"); err != nil || p.ID() != "anthropic" {
		t.Fatalf("Resolve(fast) = %v, %v, want anthropic", p, err)
	}
	if p, modelID, err := r.Resolve("default"); err != nil || p.ID() != "anthropic" || modelID != "claude-sonnet-4-6" {
		t.Fatalf("Alias(default) failed: p=%v model=%q err=%v", p, modelID, err)
	}
}

func TestOpenAIStrictSchemaUsageWatermarkAndGeminiRefInlining(t *testing.T) {
	// 1. OpenAI strict schema normalizes additionalProperties:false + required + nullable optional fields.
	rawSchema := json.RawMessage(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"action": {"type": "string"},
			"note": {"type": "string"}
		},
		"required": ["action"]
	}`)
	enc, err := (llmprovider.OpenAICodec{ProviderID: "deepseek", Dialect: llmprovider.DialectOpenAI}).EncodeRequest(runtime.ModelRequest{
		Model:          "gpt-5",
		Messages:       []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
		ResponseFormat: &runtime.ResponseFormat{Name: "out", Schema: rawSchema, Strict: true},
	})
	if err != nil {
		t.Fatalf("OpenAI EncodeRequest: %v", err)
	}
	var oaiBody map[string]any
	if err := json.Unmarshal(enc.Body, &oaiBody); err != nil {
		t.Fatal(err)
	}
	rf := oaiBody["response_format"].(map[string]any)["json_schema"].(map[string]any)["schema"].(map[string]any)
	if rf["additionalProperties"] != false {
		t.Fatalf("expected additionalProperties=false, got %v", rf["additionalProperties"])
	}
	if _, hasSchema := rf["$schema"]; hasSchema {
		t.Fatal("expected $schema stripped")
	}
	reqList, _ := rf["required"].([]any)
	if len(reqList) != 2 {
		t.Fatalf("expected all properties in required under strict mode, got %v", reqList)
	}

	// 2. OpenAI stream deduplicates cumulative usage chunks and attributes errors to ProviderID.
	sse := "" +
		"data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":25}}\n\n" +
		"data: {\"error\":{\"message\":\"rate limited\",\"type\":\"rate_limit_error\",\"code\":429}}\n\n"
	st := (llmprovider.OpenAICodec{ProviderID: "deepseek", Dialect: llmprovider.DialectDeepSeek}).DecodeStream(io.NopCloser(strings.NewReader(sse)))
	var total runtime.Usage
	var streamErr error
	for {
		ev, nerr := st.Next()
		if nerr != nil {
			streamErr = nerr
			break
		}
		if ev.Type == runtime.ModelEventUsage && ev.Usage != nil {
			total.Add(*ev.Usage)
		}
	}
	if total.InputTokens != 100 || total.OutputTokens != 25 {
		t.Fatalf("cumulative usage double-counted: got %+v, want in=100 out=25", total)
	}
	if streamErr == nil || !strings.Contains(streamErr.Error(), "deepseek") {
		t.Fatalf("expected error attributed to deepseek, got %v", streamErr)
	}

	// 3. Gemini schema inlines $defs/$ref before stripping $defs.
	nestedSchema := json.RawMessage(`{
		"type": "object",
		"$defs": {
			"Item": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]}
		},
		"properties": {
			"item": {"$ref": "#/$defs/Item"}
		}
	}`)
	gemEnc, err := (llmprovider.GeminiCodec{}).EncodeRequest(runtime.ModelRequest{
		Model:          "gemini-2.5-pro",
		Messages:       []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
		ResponseFormat: &runtime.ResponseFormat{Name: "out", Schema: nestedSchema, Strict: true},
	})
	if err != nil {
		t.Fatalf("Gemini EncodeRequest: %v", err)
	}
	if strings.Contains(string(gemEnc.Body), `"$ref"`) || strings.Contains(string(gemEnc.Body), `"$defs"`) {
		t.Fatalf("expected Gemini schema to inline $ref and strip $defs, got: %s", string(gemEnc.Body))
	}
	if !strings.Contains(string(gemEnc.Body), `"id"`) {
		t.Fatalf("expected inlined Item.id field in Gemini schema, got: %s", string(gemEnc.Body))
	}
}

func isErrKind(err error, want runtime.ErrorKind) bool {
	kind, _ := runtime.ClassifyError(err)
	return kind == want
}

type failingReader struct {
	err error
}

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
func (f failingReader) Close() error             { return nil }

func TestProviderStreamDisconnectRetriesAndCancelPreservesChain(t *testing.T) {
	// 1. Pre-token mid-stream io.ErrUnexpectedEOF is classified as retryable ErrKindNetwork and retried by NewModel.
	attempts := 0
	client := newMockClient(func(_ *http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       failingReader{err: io.ErrUnexpectedEOF},
			}, nil
		}
		sse := "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	})
	p := llmprovider.NewOpenAI(llmprovider.OpenAIConfig{APIKey: "k", BaseURL: "https://api.test", HTTPClient: client})
	model := llmprovider.NewModel(p, runtime.RetryPolicyFunc(func(attempt int, err error) runtime.RetryDecision {
		_, retryable := runtime.ClassifyError(err)
		return runtime.RetryDecision{Retry: attempt < 2 && retryable}
	}))
	resp, err := model.Generate(context.Background(), runtime.ModelRequest{
		Model:    "gpt-5",
		Messages: []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
	})
	if err != nil {
		t.Fatalf("expected pre-token stream disconnect to retry and succeed, got %v", err)
	}
	if attempts != 2 || resp.Message.Text() != "recovered" {
		t.Fatalf("unexpected retry result: attempts=%d text=%q", attempts, resp.Message.Text())
	}

	// 2. context.Canceled from HTTPClient.Do preserves errors.Is(err, context.Canceled) and is non-retryable.
	cancelClient := newMockClient(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	})
	pc := llmprovider.NewOpenAI(llmprovider.OpenAIConfig{APIKey: "k", BaseURL: "https://api.test", HTTPClient: cancelClient})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, cerr := pc.Stream(ctx, runtime.ModelRequest{Model: "gpt-5"})
	if !errors.Is(cerr, context.Canceled) {
		t.Fatalf("expected errors.Is(err, context.Canceled), got %v", cerr)
	}
	if _, retryable := runtime.ClassifyError(cerr); retryable {
		t.Fatalf("expected canceled request to be non-retryable, got %v", cerr)
	}
}
