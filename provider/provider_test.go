package provider_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/provider"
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

	ds := provider.NewDeepSeek(provider.DeepSeekConfig{
		APIKey:  "ds-test-key",
		BaseURL: "https://api.deepseek.test",
		Client:  client,
	})

	stream, err := ds.Stream(context.Background(), agent.ModelRequest{
		Model:     "deepseek-reasoner",
		MaxTokens: 2048,
		Reasoning: agent.ReasoningHigh,
		Messages: []agent.Message{
			{Role: agent.RoleUser, Blocks: []agent.ContentBlock{agent.TextBlock("hi")}},
			{
				Role: agent.RoleAssistant,
				Blocks: []agent.ContentBlock{
					agent.ThoughtBlock("prior thought"),
					{Type: agent.BlockToolCall, ToolCall: &agent.ToolCall{ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"a.md"}`)}},
				},
			},
			{
				Role: agent.RoleTool,
				Blocks: []agent.ContentBlock{
					{Type: agent.BlockToolResult, ToolResult: &agent.ToolResult{ToolCallID: "c1", Name: "read", Content: "ok"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var thought, text string
	var usage agent.Usage
	for {
		ev, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		switch ev.Type {
		case agent.ModelEventThoughtDelta:
			thought += ev.Delta
		case agent.ModelEventTextDelta:
			text += ev.Delta
		case agent.ModelEventUsage:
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
	if _, hasEffort := captured["reasoning_effort"]; hasEffort {
		t.Fatalf("deepseek should not receive reasoning_effort")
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

	makeProv := func(caseName string) *provider.HTTPProvider {
		return provider.NewHTTPProvider(provider.Spec{
			ID:         "test",
			BaseURL:    "https://api.example.test",
			Headers:    map[string]string{"X-Case": caseName},
			Codec:      provider.OpenAICodec{Dialect: provider.DialectCompat},
			HTTPClient: client,
		})
	}

	_, err := makeProv("rate").Stream(context.Background(), agent.ModelRequest{Model: "m"})
	if !provider.IsErrorKind(err, provider.ErrRateLimit) {
		t.Fatalf("expected ErrRateLimit, got %v", err)
	}
	var ae *provider.APIError
	if !errors.As(err, &ae) || !ae.Retryable() {
		t.Fatalf("expected retryable APIError, got %v", err)
	}

	_, err = makeProv("ctx").Stream(context.Background(), agent.ModelRequest{Model: "m"})
	if !provider.IsErrorKind(err, provider.ErrContextOverflow) {
		t.Fatalf("expected ErrContextOverflow, got %v", err)
	}

	_, err = makeProv("auth").Stream(context.Background(), agent.ModelRequest{Model: "m"})
	if !provider.IsErrorKind(err, provider.ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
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
	g := provider.NewGemini(provider.GeminiConfig{APIKey: "k", BaseURL: "https://gemini.test", Client: client})
	stream, err := g.Stream(context.Background(), agent.ModelRequest{Model: "gemini-2.5-flash"})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var usage agent.Usage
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
		if ev.Type == agent.ModelEventUsage && ev.Usage != nil {
			usage.Add(*ev.Usage)
		}
		if ev.Type == agent.ModelEventToolCall {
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
	enc, err := provider.GeminiCodec{}.EncodeRequest(agent.ModelRequest{
		Model: "gemini-2.5-flash",
		Messages: []agent.Message{
			{
				Role: agent.RoleAssistant,
				Blocks: []agent.ContentBlock{
					{Type: agent.BlockThought, Thought: "plan", Signature: "sig-think"},
					{Type: agent.BlockToolCall, Signature: "sig-tool", ToolCall: &agent.ToolCall{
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

	r := provider.NewRouter("deepseek", provider.NewDeepSeek(provider.DeepSeekConfig{
		APIKey:  "k",
		BaseURL: "https://api.deepseek.test",
		Client:  client,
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
	ids := map[string]agent.ModelInfo{}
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
