package provider

import (
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// OpenAIDialect captures small protocol variations across OpenAI-compatible vendors.
type OpenAIDialect struct {
	Path                     string // defaults to "/chat/completions"
	MaxTokensField           string // "max_tokens" or "max_completion_tokens"
	IncludeStreamUsage       bool
	SendReasoningEffort      bool
	SendThinkingToggle       bool // DeepSeek thinking.type enabled/disabled
	EchoReasoningInToolTurns bool // required by DeepSeek when the request carries tools
	SplitThinkTags           bool // peel <think> spans leaked into delta.content
	SupportsJSONSchema       bool // true for OpenAI json_schema response_format; false falls back to json_object
}

var (
	DialectOpenAI = OpenAIDialect{
		Path:                "/chat/completions",
		MaxTokensField:      "max_completion_tokens",
		IncludeStreamUsage:  true,
		SendReasoningEffort: true,
		SupportsJSONSchema:  true,
	}
	DialectDeepSeek = OpenAIDialect{
		Path:                     "/chat/completions",
		MaxTokensField:           "max_tokens",
		IncludeStreamUsage:       true,
		SendReasoningEffort:      true,
		SendThinkingToggle:       true,
		EchoReasoningInToolTurns: true,
		SplitThinkTags:           true,
	}
	DialectCompat = OpenAIDialect{
		Path:               "/chat/completions",
		MaxTokensField:     "max_tokens",
		IncludeStreamUsage: true,
		SplitThinkTags:     true,
	}
)

type OpenAICodec struct {
	ProviderID string // optional provider ID for stream error attribution (defaults to "openai")
	Dialect    OpenAIDialect
}

func (c OpenAICodec) EncodeRequest(req runtime.ModelRequest) (EncodedRequest, error) {
	d := c.Dialect
	if d.Path == "" {
		d.Path = "/chat/completions"
	}
	if d.MaxTokensField == "" {
		d.MaxTokensField = "max_tokens"
	}

	payload := map[string]any{
		"model":    req.Model,
		"stream":   true,
		"messages": encodeOpenAIMessages(req.System, req.Messages, d, len(req.Tools) > 0),
	}
	if d.IncludeStreamUsage {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.MaxTokens > 0 {
		payload[d.MaxTokensField] = req.MaxTokens
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  decodeToolSchema(t.InputSchema),
				},
			})
		}
		payload["tools"] = tools
	}
	if d.SendThinkingToggle {
		thinkingType := "enabled"
		if req.Reasoning == runtime.ReasoningNone {
			thinkingType = "disabled"
		}
		payload["thinking"] = map[string]any{"type": thinkingType}
	}
	if d.SendReasoningEffort {
		eff := mapOpenAIReasoning(req.Reasoning)
		if d.SendThinkingToggle {
			eff = mapDeepSeekReasoning(req.Reasoning)
		}
		if eff != "" {
			payload["reasoning_effort"] = eff
		}
	}
	if req.ResponseFormat != nil {
		if d.SupportsJSONSchema && len(req.ResponseFormat.Schema) > 0 {
			if schema := prepareOpenAISchema(req.ResponseFormat.Schema, req.ResponseFormat.Strict); schema != nil {
				name := req.ResponseFormat.Name
				if name == "" {
					name = "output"
				}
				payload["response_format"] = map[string]any{
					"type": "json_schema",
					"json_schema": map[string]any{
						"name":   name,
						"schema": schema,
						"strict": req.ResponseFormat.Strict,
					},
				}
			}
		} else {
			payload["response_format"] = map[string]any{"type": "json_object"}
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return EncodedRequest{}, err
	}
	return EncodedRequest{Path: d.Path, Body: body}, nil
}

func prepareOpenAISchema(raw json.RawMessage, strict bool) any {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	return normalizeOpenAISchemaNode(parsed, strict)
}

func normalizeOpenAISchemaNode(v any, strict bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x)+1)
		for k, val := range x {
			if k == "$schema" {
				continue
			}
			out[k] = normalizeOpenAISchemaNode(val, strict)
		}
		if strict {
			if typ, _ := out["type"].(string); typ == "object" {
				if _, exists := out["additionalProperties"]; !exists {
					out["additionalProperties"] = false
				}
				if props, ok := out["properties"].(map[string]any); ok && len(props) > 0 {
					reqSet := map[string]bool{}
					var reqList []string
					if existing, ok := out["required"].([]any); ok {
						for _, item := range existing {
							if s, ok := item.(string); ok && !reqSet[s] {
								reqSet[s] = true
								reqList = append(reqList, s)
							}
						}
					}
					var missing []string
					for k := range props {
						if !reqSet[k] {
							missing = append(missing, k)
						}
					}
					sort.Strings(missing)
					for _, k := range missing {
						reqList = append(reqList, k)
						if propMap, ok := props[k].(map[string]any); ok {
							makeSchemaNullable(propMap)
						}
					}
					if len(reqList) > 0 {
						out["required"] = reqList
					}
				}
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeOpenAISchemaNode(item, strict)
		}
		return out
	default:
		return v
	}
}

func makeSchemaNullable(m map[string]any) {
	switch t := m["type"].(type) {
	case string:
		if t != "null" {
			m["type"] = []any{t, "null"}
		}
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s == "null" {
				return
			}
		}
		m["type"] = append(t, "null")
	}
}

func (c OpenAICodec) DecodeStream(body io.ReadCloser) runtime.ModelStream {
	provID := strings.TrimSpace(c.ProviderID)
	if provID == "" {
		provID = "openai"
	}
	return &openaiStream{
		providerID:    provID,
		body:          body,
		sse:           newSSEScanner(body),
		toolCallByIdx: map[int]*partialOpenAITool{},
		thinkSplit:    thinkSplitter{enabled: c.Dialect.SplitThinkTags},
	}
}

func (c OpenAICodec) EncodeListModels() EncodedRequest {
	return EncodedRequest{Method: "GET", Path: "/models"}
}

func (c OpenAICodec) DecodeListModels(body []byte) ([]runtime.ModelInfo, error) {
	var doc struct {
		Data []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			ContextLength int    `json:"context_length"`
			ContextWindow int    `json:"context_window"`
			MaxModelLen   int    `json:"max_model_len"`
			Limit         struct {
				Context int `json:"context"`
			} `json:"limit"`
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
		label := strings.TrimSpace(item.Name)
		if label == "" {
			label = id
		}
		cw := item.ContextWindow
		if cw <= 0 {
			cw = item.ContextLength
		}
		if cw <= 0 {
			cw = item.Limit.Context
		}
		if cw <= 0 {
			cw = item.MaxModelLen
		}
		out = append(out, runtime.ModelInfo{
			ID:            id,
			Label:         label,
			ContextWindow: cw,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func encodeOpenAIMessages(sys runtime.SystemPrompt, msgs []runtime.Message, d OpenAIDialect, hasTools bool) []map[string]any {
	var out []map[string]any
	sysText := strings.TrimSpace(strings.TrimSpace(sys.StaticPrefix) + "\n\n" + strings.TrimSpace(sys.DynamicSuffix))
	if sysText != "" {
		out = append(out, map[string]any{"role": "system", "content": sysText})
	}
	for _, m := range msgs {
		switch m.Role {
		case runtime.RoleTool:
			var imageParts []map[string]any
			for _, b := range m.Blocks {
				if b.Type == runtime.BlockToolResult && b.ToolResult != nil {
					out = append(out, map[string]any{
						"role":         "tool",
						"tool_call_id": b.ToolResult.ToolCallID,
						"content":      b.ToolResult.TextContent(),
					})
					if b.ToolResult.HasImages() {
						for _, tb := range b.ToolResult.Blocks {
							if tb.Type == runtime.BlockImage && tb.ImageData != "" {
								imageParts = append(imageParts, map[string]any{
									"type": "image_url",
									"image_url": map[string]string{
										"url": "data:" + tb.MimeType + ";base64," + tb.ImageData,
									},
								})
							}
						}
					}
				}
			}
			if len(imageParts) > 0 {
				parts := append([]map[string]any{{"type": "text", "text": "Images returned by tool call:"}}, imageParts...)
				out = append(out, map[string]any{"role": "user", "content": parts})
			}
		case runtime.RoleAssistant:
			entry := map[string]any{"role": "assistant"}
			var textParts, thoughtParts []string
			var tcs []map[string]any
			for _, b := range m.Blocks {
				switch b.Type {
				case runtime.BlockText:
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case runtime.BlockThought:
					if b.Thought != "" {
						thoughtParts = append(thoughtParts, b.Thought)
					}
				case runtime.BlockToolCall:
					if b.ToolCall != nil {
						args := string(b.ToolCall.Input)
						if strings.TrimSpace(args) == "" {
							args = "{}"
						}
						tcs = append(tcs, map[string]any{
							"id":   b.ToolCall.ID,
							"type": "function",
							"function": map[string]any{
								"name":      b.ToolCall.Name,
								"arguments": args,
							},
						})
					}
				}
			}
			if len(textParts) > 0 {
				entry["content"] = strings.Join(textParts, "")
			} else if len(tcs) > 0 {
				entry["content"] = ""
			}
			if d.EchoReasoningInToolTurns && (hasTools || len(tcs) > 0) {
				// DeepSeek requires reasoning_content on every assistant turn when tools are present,
				// including an empty string when the model emitted no visible chain-of-thought.
				entry["reasoning_content"] = strings.Join(thoughtParts, "")
			}
			if len(tcs) > 0 {
				entry["tool_calls"] = tcs
			}
			out = append(out, entry)
		default:
			hasImage := false
			for _, b := range m.Blocks {
				if b.Type == runtime.BlockImage {
					hasImage = true
					break
				}
			}
			if !hasImage {
				out = append(out, map[string]any{"role": "user", "content": m.Text()})
				continue
			}
			var parts []map[string]any
			for _, b := range m.Blocks {
				switch b.Type {
				case runtime.BlockText:
					if b.Text != "" {
						parts = append(parts, map[string]any{"type": "text", "text": b.Text})
					}
				case runtime.BlockImage:
					if b.ImageData != "" {
						parts = append(parts, map[string]any{
							"type": "image_url",
							"image_url": map[string]string{
								"url": "data:" + b.MimeType + ";base64," + b.ImageData,
							},
						})
					}
				}
			}
			out = append(out, map[string]any{"role": "user", "content": parts})
		}
	}
	return out
}

func mapOpenAIReasoning(r runtime.ReasoningEffort) string {
	switch r {
	case runtime.ReasoningNone:
		return "none"
	case runtime.ReasoningLow:
		return "low"
	case runtime.ReasoningMedium:
		return "medium"
	case runtime.ReasoningHigh, runtime.ReasoningMax:
		return "high"
	default:
		return ""
	}
}

func mapDeepSeekReasoning(r runtime.ReasoningEffort) string {
	switch r {
	case runtime.ReasoningNone:
		return "none"
	case runtime.ReasoningLow:
		return "low"
	case runtime.ReasoningMedium, runtime.ReasoningHigh:
		return "high"
	case runtime.ReasoningMax:
		return "max"
	default:
		return ""
	}
}

type partialOpenAITool struct {
	idx  int
	seq  int
	id   string
	name string
	buf  strings.Builder
}

type flexText string

func (f *flexText) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*f = ""
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*f = flexText(s)
		return nil
	}
	if data[0] == '[' {
		var parts []struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(data, &parts); err != nil {
			return err
		}
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		*f = flexText(b.String())
		return nil
	}
	return nil
}

type openaiSSEChunk struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
	Choices []struct {
		Delta struct {
			Content          flexText `json:"content"`
			ReasoningContent flexText `json:"reasoning_content"`
			Reasoning        flexText `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens           int `json:"prompt_tokens"`
		CompletionTokens       int `json:"completion_tokens"`
		PromptCacheHitTokens   int `json:"prompt_cache_hit_tokens"`
		CacheCreationInputToks int `json:"cache_creation_input_tokens"`
		PromptTokensDetails    *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

type openaiStream struct {
	providerID    string
	body          io.ReadCloser
	sse           *sseScanner
	toolCallList  []*partialOpenAITool
	toolCallByIdx map[int]*partialOpenAITool
	pending       []runtime.ModelEvent
	flushed       bool
	thinkSplit    thinkSplitter
	usage         usageWatermarks
}

func (s *openaiStream) Close() error { return s.body.Close() }

func (s *openaiStream) flushThink() {
	for _, piece := range s.thinkSplit.Flush() {
		s.emitThinkPiece(piece)
	}
}

func (s *openaiStream) emitThinkPiece(piece thinkPiece) {
	if piece.text == "" {
		return
	}
	if piece.thought {
		s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Delta: piece.text})
		return
	}
	s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventTextDelta, Delta: piece.text})
}

func (s *openaiStream) flushTools() {
	s.flushThink()
	if s.flushed || len(s.toolCallList) == 0 {
		return
	}
	s.flushed = true
	ordered := make([]*partialOpenAITool, len(s.toolCallList))
	copy(ordered, s.toolCallList)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].idx != ordered[j].idx {
			return ordered[i].idx < ordered[j].idx
		}
		return ordered[i].seq < ordered[j].seq
	})
	for _, pt := range ordered {
		args := strings.TrimSpace(pt.buf.String())
		if args == "" {
			args = "{}"
		}
		s.pending = append(s.pending, runtime.ModelEvent{
			Type: runtime.ModelEventToolCall,
			ToolCall: &runtime.ToolCall{
				ID:    pt.id,
				Name:  pt.name,
				Input: json.RawMessage(args),
			},
		})
	}
}

func (s *openaiStream) Next() (runtime.ModelEvent, error) {
	if len(s.pending) > 0 {
		ev := s.pending[0]
		s.pending = s.pending[1:]
		return ev, nil
	}
	for {
		raw, err := s.sse.Next()
		if errors.Is(err, io.EOF) {
			s.flushTools()
			if len(s.pending) > 0 {
				ev := s.pending[0]
				s.pending = s.pending[1:]
				return ev, nil
			}
			return runtime.ModelEvent{}, io.EOF
		}
		if err != nil {
			return runtime.ModelEvent{}, err
		}
		if raw.Data == "" {
			continue
		}
		if raw.Data == "[DONE]" {
			s.flushTools()
			if len(s.pending) > 0 {
				ev := s.pending[0]
				s.pending = s.pending[1:]
				return ev, nil
			}
			return runtime.ModelEvent{}, io.EOF
		}
		var doc openaiSSEChunk
		if json.Unmarshal([]byte(raw.Data), &doc) != nil {
			continue
		}
		if doc.Error != nil {
			status := 0
			errType := doc.Error.Type
			switch c := doc.Error.Code.(type) {
			case float64:
				status = int(c)
			case string:
				if errType == "" {
					errType = c
				} else if c != "" {
					errType += " " + c
				}
			}
			return runtime.ModelEvent{}, classifyStreamError(s.providerID, status, errType, doc.Error.Message)
		}
		if doc.Usage != nil {
			u := runtime.Usage{
				InputTokens:      doc.Usage.PromptTokens,
				OutputTokens:     doc.Usage.CompletionTokens,
				CacheWriteTokens: doc.Usage.CacheCreationInputToks,
			}
			if doc.Usage.PromptTokensDetails != nil {
				u.CacheReadTokens = doc.Usage.PromptTokensDetails.CachedTokens
			}
			// DeepSeek reports cache hit tokens directly at top level.
			if doc.Usage.PromptCacheHitTokens > 0 {
				u.CacheReadTokens = doc.Usage.PromptCacheHitTokens
			}
			if d, ok := s.usage.delta(u); ok {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventUsage, Usage: &d})
			}
		}
		if len(doc.Choices) > 0 {
			ch := doc.Choices[0]
			if r := string(ch.Delta.ReasoningContent); r != "" {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Delta: r})
			} else if r := string(ch.Delta.Reasoning); r != "" {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Delta: r})
			}
			if c := string(ch.Delta.Content); c != "" {
				for _, piece := range s.thinkSplit.Push(c) {
					s.emitThinkPiece(piece)
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				pt := s.toolCallByIdx[tc.Index]
				// Some OpenAI-compatible gateways emit multiple tool calls with index=0
				// and distinct IDs; open a fresh slot instead of corrupting the previous call.
				if pt == nil || (tc.ID != "" && pt.id != "" && pt.id != tc.ID) {
					pt = &partialOpenAITool{idx: tc.Index, seq: len(s.toolCallList)}
					s.toolCallList = append(s.toolCallList, pt)
					s.toolCallByIdx[tc.Index] = pt
				}
				if tc.ID != "" {
					pt.id = tc.ID
				}
				if tc.Function.Name != "" {
					pt.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					pt.buf.WriteString(tc.Function.Arguments)
				}
			}
			if ch.FinishReason != "" {
				s.flushTools()
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventDone, StopReason: ch.FinishReason})
			}
		}
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
	}
}
