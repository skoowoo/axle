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
	Dialect OpenAIDialect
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
			var params any = map[string]any{"type": "object", "properties": map[string]any{}}
			if len(t.InputSchema) > 0 {
				_ = json.Unmarshal(t.InputSchema, &params)
			}
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  params,
				},
			})
		}
		payload["tools"] = tools
	}
	if d.SendThinkingToggle {
		thinkingType := "enabled"
		if req.Reasoning == runtime.ReasoningOff {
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
			var schema any
			if json.Unmarshal(req.ResponseFormat.Schema, &schema) == nil {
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

func (c OpenAICodec) DecodeStream(body io.ReadCloser) runtime.ModelStream {
	return &openaiStream{
		body:       body,
		sse:        newSSEScanner(body),
		toolCalls:  map[int]*partialOpenAITool{},
		thinkSplit: thinkSplitter{enabled: c.Dialect.SplitThinkTags},
	}
}

func (c OpenAICodec) EncodeListModels() EncodedRequest {
	return EncodedRequest{Method: "GET", Path: "/models"}
}

func (c OpenAICodec) DecodeListModels(body []byte) ([]runtime.ModelInfo, error) {
	var doc struct {
		Data []struct {
			ID string `json:"id"`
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
		out = append(out, runtime.ModelInfo{ID: id, Label: id})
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
	case runtime.ReasoningMinimal, runtime.ReasoningLow:
		return "low"
	case runtime.ReasoningMedium:
		return "medium"
	case runtime.ReasoningHigh, runtime.ReasoningXHigh, runtime.ReasoningMax:
		return "high"
	default:
		return ""
	}
}

func mapDeepSeekReasoning(r runtime.ReasoningEffort) string {
	switch r {
	case runtime.ReasoningMinimal, runtime.ReasoningLow:
		return "low"
	case runtime.ReasoningMedium, runtime.ReasoningHigh, runtime.ReasoningXHigh:
		return "high"
	case runtime.ReasoningMax:
		return "max"
	case runtime.ReasoningOff:
		return "none"
	default:
		return ""
	}
}

type partialOpenAITool struct {
	id   string
	name string
	buf  strings.Builder
}

type openaiStream struct {
	body       io.ReadCloser
	sse        *sseScanner
	toolCalls  map[int]*partialOpenAITool
	pending    []runtime.ModelEvent
	flushed    bool
	thinkSplit thinkSplitter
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
	if s.flushed || len(s.toolCalls) == 0 {
		return
	}
	s.flushed = true
	idxs := make([]int, 0, len(s.toolCalls))
	for i := range s.toolCalls {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	for _, i := range idxs {
		pt := s.toolCalls[i]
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
		var doc map[string]any
		if json.Unmarshal([]byte(raw.Data), &doc) != nil {
			continue
		}
		if uMap, ok := doc["usage"].(map[string]any); ok {
			u := parseOpenAIUsage(uMap)
			if u.Total() > 0 {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventUsage, Usage: &u})
			}
		}
		if choices, ok := doc["choices"].([]any); ok && len(choices) > 0 {
			ch, _ := choices[0].(map[string]any)
			delta, _ := ch["delta"].(map[string]any)
			if r := deltaText(delta["reasoning_content"]); r != "" {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Delta: r})
			} else if r := deltaText(delta["reasoning"]); r != "" {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Delta: r})
			}
			if c := deltaText(delta["content"]); c != "" {
				for _, piece := range s.thinkSplit.Push(c) {
					s.emitThinkPiece(piece)
				}
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, item := range tcs {
					tm, _ := item.(map[string]any)
					idx := int(jsonNum(tm["index"]))
					pt := s.toolCalls[idx]
					if pt == nil {
						pt = &partialOpenAITool{}
						s.toolCalls[idx] = pt
					}
					if id, _ := tm["id"].(string); id != "" {
						pt.id = id
					}
					if fn, ok := tm["function"].(map[string]any); ok {
						if name, _ := fn["name"].(string); name != "" {
							pt.name = name
						}
						if args, _ := fn["arguments"].(string); args != "" {
							pt.buf.WriteString(args)
						}
					}
				}
			}
			if fr, _ := ch["finish_reason"].(string); fr != "" {
				s.flushTools()
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventDone, StopReason: fr})
			}
		}
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
	}
}

func parseOpenAIUsage(uMap map[string]any) runtime.Usage {
	u := runtime.Usage{
		InputTokens:  int(jsonNum(uMap["prompt_tokens"])),
		OutputTokens: int(jsonNum(uMap["completion_tokens"])),
	}
	if details, ok := uMap["prompt_tokens_details"].(map[string]any); ok {
		u.CacheReadTokens = int(jsonNum(details["cached_tokens"]))
	}
	// DeepSeek reports cache hit tokens directly at top level.
	if hit := int(jsonNum(uMap["prompt_cache_hit_tokens"])); hit > 0 {
		u.CacheReadTokens = hit
	}
	return u
}
