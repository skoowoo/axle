package provider

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

func NewAnthropic(cfg AnthropicConfig) *HTTPProvider {
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.anthropic.com"
	}
	return NewHTTPProvider(HTTPConfig{
		ID:           "anthropic",
		BaseURL:      base,
		DefaultModel: "claude-sonnet-4-5",
		Headers:      map[string]string{"anthropic-version": "2023-06-01"},
		Auth:         HeaderAuth("anthropic", "x-api-key", cfg.APIKey),
		Codec:        AnthropicCodec{},
		HTTPClient:   cfg.Client,
		Models: []runtime.ModelInfo{
			{ID: "claude-sonnet-4-5", Provider: "anthropic", Label: "Claude Sonnet 4.5", ContextWindow: 200_000, Vision: true, Reasoning: true},
			{ID: "claude-opus-4-5", Provider: "anthropic", Label: "Claude Opus 4.5", ContextWindow: 200_000, Vision: true, Reasoning: true},
			{ID: "claude-haiku-4-5", Provider: "anthropic", Label: "Claude Haiku 4.5", ContextWindow: 200_000, Vision: true, Reasoning: true},
		},
	})
}

type AnthropicCodec struct{}

func (AnthropicCodec) EncodeRequest(req runtime.ModelRequest) (EncodedRequest, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"stream":     true,
		"messages":   buildAnthropicMessages(req.Messages),
	}
	if sys := buildAnthropicSystem(req.System); len(sys) > 0 {
		payload["system"] = sys
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for i, t := range req.Tools {
			schema := any(map[string]any{"type": "object", "properties": map[string]any{}})
			if len(t.InputSchema) > 0 {
				var parsed any
				if json.Unmarshal(t.InputSchema, &parsed) == nil {
					schema = parsed
				}
			}
			entry := map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": schema,
			}
			if i == len(req.Tools)-1 {
				entry["cache_control"] = map[string]string{"type": "ephemeral"}
			}
			tools = append(tools, entry)
		}
		payload["tools"] = tools
	}
	if budget := anthropicThinkingBudget(req.Reasoning); budget > 0 {
		if maxTokens <= budget {
			payload["max_tokens"] = budget + 4096
		}
		payload["thinking"] = map[string]any{
			"type":          "enabled",
			"budget_tokens": budget,
		}
	}
	if req.ResponseFormat != nil && len(req.ResponseFormat.Schema) > 0 {
		if schema := prepareAnthropicSchema(req.ResponseFormat.Schema); schema != nil {
			payload["output_config"] = map[string]any{
				"format": map[string]any{
					"type":   "json_schema",
					"schema": schema,
				},
			}
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return EncodedRequest{}, err
	}
	return EncodedRequest{Path: "/v1/messages", Body: body}, nil
}

func (AnthropicCodec) DecodeStream(body io.ReadCloser) runtime.ModelStream {
	return &anthropicStream{
		body:      body,
		sse:       newSSEScanner(body),
		toolCalls: map[int]*partialAnthropicTool{},
	}
}

func (AnthropicCodec) EncodeListModels() EncodedRequest {
	return EncodedRequest{Method: "GET", Path: "/v1/models", Query: "limit=100"}
}

func (AnthropicCodec) DecodeListModels(body []byte) ([]runtime.ModelInfo, error) {
	var doc struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	out := make([]runtime.ModelInfo, 0, len(doc.Data))
	for _, item := range doc.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		label := strings.TrimSpace(item.DisplayName)
		if label == "" {
			label = id
		}
		out = append(out, runtime.ModelInfo{ID: id, Label: label, ContextWindow: 200_000, Vision: true, Reasoning: true})
	}
	return out, nil
}

func buildAnthropicSystem(sys runtime.SystemPrompt) []map[string]any {
	var out []map[string]any
	if strings.TrimSpace(sys.StaticPrefix) != "" {
		out = append(out, map[string]any{
			"type":          "text",
			"text":          sys.StaticPrefix,
			"cache_control": map[string]string{"type": "ephemeral"},
		})
	}
	if strings.TrimSpace(sys.DynamicSuffix) != "" {
		out = append(out, map[string]any{
			"type": "text",
			"text": sys.DynamicSuffix,
		})
	}
	return out
}

func buildAnthropicMessages(msgs []runtime.Message) []map[string]any {
	var out []map[string]any
	lastPersistedMsg := -1
	lastPersistedBlock := -1
	for _, m := range msgs {
		role := "user"
		if m.Role == runtime.RoleAssistant {
			role = "assistant"
		}
		isEphemeral, _ := m.Meta["ephemeral"].(bool)
		var blocks []map[string]any
		for _, b := range m.Blocks {
			switch b.Type {
			case runtime.BlockText:
				if b.Text != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": b.Text})
				}
			case runtime.BlockThought:
				if b.Thought != "" && b.Signature != "" && (b.SignatureProvider == "" || b.SignatureProvider == "anthropic") {
					blocks = append(blocks, map[string]any{"type": "thinking", "thinking": b.Thought, "signature": b.Signature})
				}
			case runtime.BlockImage:
				if b.ImageData != "" {
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": b.MimeType,
							"data":       b.ImageData,
						},
					})
				}
			case runtime.BlockToolCall:
				if b.ToolCall != nil {
					var input any = map[string]any{}
					if len(b.ToolCall.Input) > 0 {
						_ = json.Unmarshal(b.ToolCall.Input, &input)
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    b.ToolCall.ID,
						"name":  b.ToolCall.Name,
						"input": input,
					})
				}
			case runtime.BlockToolResult:
				if b.ToolResult != nil {
					var content any = b.ToolResult.TextContent()
					if b.ToolResult.HasImages() {
						var contentBlocks []map[string]any
						for _, tb := range b.ToolResult.ContentBlocks() {
							switch tb.Type {
							case runtime.BlockText:
								if tb.Text != "" {
									contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": tb.Text})
								}
							case runtime.BlockImage:
								if tb.ImageData != "" {
									contentBlocks = append(contentBlocks, map[string]any{
										"type": "image",
										"source": map[string]any{
											"type":       "base64",
											"media_type": tb.MimeType,
											"data":       tb.ImageData,
										},
									})
								}
							}
						}
						if len(contentBlocks) > 0 {
							content = contentBlocks
						}
					}
					blocks = append(blocks, map[string]any{
						"type":        "tool_result",
						"tool_use_id": b.ToolResult.ToolCallID,
						"content":     content,
						"is_error":    b.ToolResult.IsError,
					})
				}
			}
		}
		if len(blocks) == 0 {
			continue
		}
		// Anthropic requires strictly alternating user/assistant messages.
		targetIdx := len(out)
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			targetIdx = len(out) - 1
			prev := out[targetIdx]["content"].([]map[string]any)
			out[targetIdx]["content"] = append(prev, blocks...)
		} else {
			out = append(out, map[string]any{"role": role, "content": blocks})
		}
		if !isEphemeral {
			merged := out[targetIdx]["content"].([]map[string]any)
			for bi := len(merged) - 1; bi >= 0; bi-- {
				if merged[bi]["type"] != "thinking" {
					lastPersistedMsg = targetIdx
					lastPersistedBlock = bi
					break
				}
			}
		}
	}
	// Mark the tail of persisted conversation history with an ephemeral cache breakpoint
	// so multi-step tool loops and multi-turn chats reuse cached history on Anthropic.
	if lastPersistedMsg >= 0 && lastPersistedBlock >= 0 {
		content := out[lastPersistedMsg]["content"].([]map[string]any)
		content[lastPersistedBlock]["cache_control"] = map[string]string{"type": "ephemeral"}
	}
	return out
}

func anthropicThinkingBudget(r runtime.ReasoningEffort) int {
	switch r {
	case runtime.ReasoningMinimal:
		return 1024
	case runtime.ReasoningLow:
		return 2048
	case runtime.ReasoningMedium:
		return 4096
	case runtime.ReasoningHigh:
		return 8192
	case runtime.ReasoningXHigh, runtime.ReasoningMax:
		return 16384
	default:
		return 0
	}
}

type partialAnthropicTool struct {
	id   string
	name string
	buf  strings.Builder
}

type anthropicStream struct {
	body      io.ReadCloser
	sse       *sseScanner
	toolCalls map[int]*partialAnthropicTool
	pending   []runtime.ModelEvent
	lastUsage runtime.Usage
}

func (s *anthropicStream) Close() error { return s.body.Close() }

func (s *anthropicStream) emitUsageDelta(cur runtime.Usage) (runtime.Usage, bool) {
	merged := s.lastUsage
	if cur.InputTokens > merged.InputTokens {
		merged.InputTokens = cur.InputTokens
	}
	if cur.OutputTokens > merged.OutputTokens {
		merged.OutputTokens = cur.OutputTokens
	}
	if cur.CacheReadTokens > merged.CacheReadTokens {
		merged.CacheReadTokens = cur.CacheReadTokens
	}
	if cur.CacheWriteTokens > merged.CacheWriteTokens {
		merged.CacheWriteTokens = cur.CacheWriteTokens
	}
	delta := runtime.Usage{
		InputTokens:      merged.InputTokens - s.lastUsage.InputTokens,
		OutputTokens:     merged.OutputTokens - s.lastUsage.OutputTokens,
		CacheReadTokens:  merged.CacheReadTokens - s.lastUsage.CacheReadTokens,
		CacheWriteTokens: merged.CacheWriteTokens - s.lastUsage.CacheWriteTokens,
	}
	s.lastUsage = merged
	return delta, delta.Total() > 0
}

func prepareAnthropicSchema(raw json.RawMessage) any {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	return normalizeAnthropicSchemaNode(parsed)
}

func normalizeAnthropicSchemaNode(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x)+1)
		for k, val := range x {
			if k == "$schema" {
				continue
			}
			out[k] = normalizeAnthropicSchemaNode(val)
		}
		if typ, _ := out["type"].(string); typ == "object" {
			if _, exists := out["additionalProperties"]; !exists {
				out["additionalProperties"] = false
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeAnthropicSchemaNode(item)
		}
		return out
	default:
		return v
	}
}

type anthropicUsageWire struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

func (u *anthropicUsageWire) toUsage() runtime.Usage {
	if u == nil {
		return runtime.Usage{}
	}
	// Normalize InputTokens to total prompt tokens (uncached + cache read + cache write)
	// so Usage.InputTokens has identical semantics across Anthropic, OpenAI, DeepSeek, and Gemini.
	return runtime.Usage{
		InputTokens:      u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
	}
}

type anthropicSSEEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *anthropicUsageWire `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicUsageWire `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (s *anthropicStream) Next() (runtime.ModelEvent, error) {
	if len(s.pending) > 0 {
		ev := s.pending[0]
		s.pending = s.pending[1:]
		return ev, nil
	}
	for {
		raw, err := s.sse.Next()
		if err != nil {
			return runtime.ModelEvent{}, err
		}
		if raw.Data == "" || raw.Data == "[DONE]" {
			continue
		}
		var doc anthropicSSEEvent
		if json.Unmarshal([]byte(raw.Data), &doc) != nil {
			continue
		}
		switch doc.Type {
		case "message_start":
			if doc.Message != nil && doc.Message.Usage != nil {
				if delta, has := s.emitUsageDelta(doc.Message.Usage.toUsage()); has {
					return runtime.ModelEvent{Type: runtime.ModelEventUsage, Usage: &delta}, nil
				}
			}
		case "content_block_start":
			if doc.ContentBlock != nil && doc.ContentBlock.Type == "tool_use" {
				s.toolCalls[doc.Index] = &partialAnthropicTool{
					id:   doc.ContentBlock.ID,
					name: doc.ContentBlock.Name,
				}
			}
		case "content_block_delta":
			if doc.Delta == nil {
				continue
			}
			switch doc.Delta.Type {
			case "text_delta":
				if doc.Delta.Text != "" {
					return runtime.ModelEvent{Type: runtime.ModelEventTextDelta, Delta: doc.Delta.Text}, nil
				}
			case "thinking_delta":
				if doc.Delta.Thinking != "" {
					return runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Delta: doc.Delta.Thinking}, nil
				}
			case "signature_delta":
				if doc.Delta.Signature != "" {
					return runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Signature: doc.Delta.Signature}, nil
				}
			case "input_json_delta":
				if pt, ok := s.toolCalls[doc.Index]; ok && doc.Delta.PartialJSON != "" {
					pt.buf.WriteString(doc.Delta.PartialJSON)
				}
			}
		case "content_block_stop":
			if pt, ok := s.toolCalls[doc.Index]; ok {
				delete(s.toolCalls, doc.Index)
				rawInput := strings.TrimSpace(pt.buf.String())
				if rawInput == "" {
					rawInput = "{}"
				}
				return runtime.ModelEvent{
					Type: runtime.ModelEventToolCall,
					ToolCall: &runtime.ToolCall{
						ID:    pt.id,
						Name:  pt.name,
						Input: json.RawMessage(rawInput),
					},
				}, nil
			}
		case "message_delta":
			if doc.Usage != nil {
				if delta, has := s.emitUsageDelta(doc.Usage.toUsage()); has {
					s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventUsage, Usage: &delta})
				}
			}
			if doc.Delta != nil && doc.Delta.StopReason != "" {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventDone, StopReason: doc.Delta.StopReason})
			}
			if len(s.pending) > 0 {
				ev := s.pending[0]
				s.pending = s.pending[1:]
				return ev, nil
			}
		case "error":
			if doc.Error != nil {
				return runtime.ModelEvent{}, errors.New("anthropic stream error: " + doc.Error.Message)
			}
		}
	}
}
