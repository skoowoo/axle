package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/agent"
)

type GeminiConfig struct {
	APIKey  string
	BaseURL string
	Client  *http.Client
}

func NewGemini(cfg GeminiConfig) *HTTPProvider {
	base := cfg.BaseURL
	if base == "" {
		base = "https://generativelanguage.googleapis.com/v1beta"
	}
	return NewHTTPProvider(Spec{
		ID:           "google",
		BaseURL:      base,
		DefaultModel: "gemini-2.5-pro",
		Auth:         HeaderAuth("google", "x-goog-api-key", cfg.APIKey),
		Codec:        GeminiCodec{},
		HTTPClient:   cfg.Client,
		Models: []agent.ModelInfo{
			{ID: "gemini-2.5-pro", Provider: "google", Label: "Gemini 2.5 Pro", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "gemini-2.5-flash", Provider: "google", Label: "Gemini 2.5 Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		},
	})
}

type GeminiCodec struct{}

func (GeminiCodec) EncodeRequest(req agent.ModelRequest) (EncodedRequest, error) {
	payload := map[string]any{
		"contents": buildGeminiContents(req.Messages),
	}
	sysText := strings.TrimSpace(strings.TrimSpace(req.System.StaticPrefix) + "\n\n" + strings.TrimSpace(req.System.DynamicSuffix))
	if sysText != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": sysText}},
		}
	}
	genCfg := map[string]any{}
	if req.MaxTokens > 0 {
		genCfg["maxOutputTokens"] = req.MaxTokens
	}
	if budget := geminiThinkingBudget(req.Reasoning); budget >= 0 {
		genCfg["thinkingConfig"] = map[string]any{
			"thinkingBudget":  budget,
			"includeThoughts": budget > 0,
		}
	}
	if req.ResponseFormat != nil {
		genCfg["responseMimeType"] = "application/json"
		if len(req.ResponseFormat.Schema) > 0 {
			if cleaned := sanitizeGeminiSchema(req.ResponseFormat.Schema); cleaned != nil {
				genCfg["responseSchema"] = cleaned
			}
		}
	}
	if len(genCfg) > 0 {
		payload["generationConfig"] = genCfg
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			var params any = map[string]any{"type": "OBJECT", "properties": map[string]any{}}
			if len(t.InputSchema) > 0 {
				if cleaned := sanitizeGeminiSchema(t.InputSchema); cleaned != nil {
					params = cleaned
				}
			}
			decls = append(decls, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  params,
			})
		}
		payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return EncodedRequest{}, err
	}
	return EncodedRequest{
		Path:  fmt.Sprintf("/models/%s:streamGenerateContent", req.Model),
		Query: "alt=sse",
		Body:  body,
	}, nil
}

func (GeminiCodec) DecodeStream(body io.ReadCloser) agent.ModelStream {
	return &geminiStream{
		body: body,
		sse:  newSSEScanner(body),
	}
}

func (GeminiCodec) EncodeListModels() EncodedRequest {
	return EncodedRequest{Method: "GET", Path: "/models", Query: "pageSize=100"}
}

func (GeminiCodec) DecodeListModels(body []byte) ([]agent.ModelInfo, error) {
	var doc struct {
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			InputTokenLimit            int      `json:"inputTokenLimit"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var out []agent.ModelInfo
	for _, m := range doc.Models {
		supportsGen := false
		for _, method := range m.SupportedGenerationMethods {
			if method == "generateContent" {
				supportsGen = true
				break
			}
		}
		if !supportsGen {
			continue
		}
		id := strings.TrimPrefix(strings.TrimSpace(m.Name), "models/")
		if id == "" {
			continue
		}
		label := strings.TrimSpace(m.DisplayName)
		if label == "" {
			label = id
		}
		out = append(out, agent.ModelInfo{
			ID:            id,
			Label:         label,
			ContextWindow: m.InputTokenLimit,
			Vision:        true,
		})
	}
	return out, nil
}

func sanitizeGeminiSchema(raw json.RawMessage) any {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	return cleanGeminiNode(parsed)
}

func cleanGeminiNode(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			switch k {
			case "$schema", "$id", "additionalProperties", "default", "title", "$defs", "definitions", "examples":
				continue
			case "type":
				// Handle JSON Schema nullable union like ["string", "null"].
				if arr, ok := val.([]any); ok {
					for _, item := range arr {
						if s, ok := item.(string); ok && s != "null" {
							out["type"] = s
							break
						}
					}
					for _, item := range arr {
						if s, ok := item.(string); ok && s == "null" {
							out["nullable"] = true
							break
						}
					}
					continue
				}
				out[k] = val
			default:
				out[k] = cleanGeminiNode(val)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cleanGeminiNode(item)
		}
		return out
	default:
		return v
	}
}

func allowGeminiSignature(provider string) bool {
	return provider == "" || provider == "google"
}

func buildGeminiContents(msgs []agent.Message) []map[string]any {
	var out []map[string]any
	for _, m := range msgs {
		role := "user"
		if m.Role == agent.RoleAssistant {
			role = "model"
		}
		var parts []map[string]any
		for _, b := range m.Blocks {
			switch b.Type {
			case agent.BlockText:
				if b.Text != "" {
					part := map[string]any{"text": b.Text}
					if b.Signature != "" && allowGeminiSignature(b.SignatureProvider) {
						part["thoughtSignature"] = b.Signature
					}
					parts = append(parts, part)
				}
			case agent.BlockThought:
				if b.Thought != "" || (b.Signature != "" && allowGeminiSignature(b.SignatureProvider)) {
					part := map[string]any{"text": b.Thought, "thought": true}
					if b.Signature != "" && allowGeminiSignature(b.SignatureProvider) {
						part["thoughtSignature"] = b.Signature
					}
					parts = append(parts, part)
				}
			case agent.BlockImage:
				if b.ImageData != "" {
					parts = append(parts, map[string]any{
						"inlineData": map[string]string{
							"mimeType": b.MimeType,
							"data":     b.ImageData,
						},
					})
				}
			case agent.BlockToolCall:
				if b.ToolCall != nil {
					var args any = map[string]any{}
					if len(b.ToolCall.Input) > 0 {
						_ = json.Unmarshal(b.ToolCall.Input, &args)
					}
					part := map[string]any{
						"functionCall": map[string]any{
							"name": b.ToolCall.Name,
							"args": args,
						},
					}
					sig := b.Signature
					sp := b.SignatureProvider
					if sig == "" && b.ToolCall.Meta != nil {
						sig, _ = b.ToolCall.Meta["signature"].(string)
						sp, _ = b.ToolCall.Meta["signatureProvider"].(string)
					}
					if sig != "" && allowGeminiSignature(sp) {
						part["thoughtSignature"] = sig
					}
					parts = append(parts, part)
				}
			case agent.BlockToolResult:
				if b.ToolResult != nil {
					name := b.ToolResult.Name
					if name == "" {
						name = b.ToolResult.ToolCallID
					}
					parts = append(parts, map[string]any{
						"functionResponse": map[string]any{
							"name": name,
							"response": map[string]any{
								"result":   b.ToolResult.TextContent(),
								"is_error": b.ToolResult.IsError,
							},
						},
					})
					if b.ToolResult.HasImages() {
						for _, tb := range b.ToolResult.Blocks {
							if tb.Type == agent.BlockImage && tb.ImageData != "" {
								parts = append(parts, map[string]any{
									"inlineData": map[string]string{
										"mimeType": tb.MimeType,
										"data":     tb.ImageData,
									},
								})
							}
						}
					}
				}
			}
		}
		if len(parts) == 0 {
			continue
		}
		// Merge adjacent same-role contents (e.g. compact summary followed by user message).
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]["parts"].([]map[string]any)
			out[len(out)-1]["parts"] = append(prev, parts...)
			continue
		}
		out = append(out, map[string]any{"role": role, "parts": parts})
	}
	return out
}

func geminiThinkingBudget(r agent.ReasoningEffort) int {
	switch r {
	case agent.ReasoningOff:
		return 0
	case agent.ReasoningMinimal:
		return 512
	case agent.ReasoningLow:
		return 2048
	case agent.ReasoningMedium:
		return 4096
	case agent.ReasoningHigh:
		return 8192
	case agent.ReasoningXHigh, agent.ReasoningMax:
		return 16384
	default:
		return -1
	}
}

type geminiStream struct {
	body      io.ReadCloser
	sse       *sseScanner
	pending   []agent.ModelEvent
	lastUsage agent.Usage
}

func (s *geminiStream) Close() error { return s.body.Close() }

func (s *geminiStream) Next() (agent.ModelEvent, error) {
	if len(s.pending) > 0 {
		ev := s.pending[0]
		s.pending = s.pending[1:]
		return ev, nil
	}
	for {
		raw, err := s.sse.Next()
		if err != nil {
			return agent.ModelEvent{}, err
		}
		if raw.Data == "" {
			continue
		}
		var doc map[string]any
		if json.Unmarshal([]byte(raw.Data), &doc) != nil {
			continue
		}
		if cands, ok := doc["candidates"].([]any); ok && len(cands) > 0 {
			cand, _ := cands[0].(map[string]any)
			if content, ok := cand["content"].(map[string]any); ok {
				if parts, ok := content["parts"].([]any); ok {
					for _, p := range parts {
						pm, _ := p.(map[string]any)
						sig, _ := pm["thoughtSignature"].(string)
						if sig == "" {
							sig, _ = pm["thought_signature"].(string)
						}
						txt, _ := pm["text"].(string)
						if txt != "" || sig != "" {
							if thought, _ := pm["thought"].(bool); thought || (txt == "" && sig != "" && pm["functionCall"] == nil) {
								s.pending = append(s.pending, agent.ModelEvent{Type: agent.ModelEventThoughtDelta, Delta: txt, Signature: sig})
							} else if txt != "" {
								s.pending = append(s.pending, agent.ModelEvent{Type: agent.ModelEventTextDelta, Delta: txt, Signature: sig})
							}
						}
						if fc, ok := pm["functionCall"].(map[string]any); ok {
							name, _ := fc["name"].(string)
							argsBytes, _ := json.Marshal(fc["args"])
							s.pending = append(s.pending, agent.ModelEvent{
								Type:      agent.ModelEventToolCall,
								Signature: sig,
								ToolCall: &agent.ToolCall{
									ID:    uuid.NewString(),
									Name:  name,
									Input: argsBytes,
								},
							})
						}
					}
				}
			}
			if fr, _ := cand["finishReason"].(string); fr != "" {
				s.pending = append(s.pending, agent.ModelEvent{Type: agent.ModelEventDone, StopReason: strings.ToLower(fr)})
			}
		}
		if um, ok := doc["usageMetadata"].(map[string]any); ok {
			cur := agent.Usage{
				InputTokens:     int(jsonNum(um["promptTokenCount"])),
				OutputTokens:    int(jsonNum(um["candidatesTokenCount"])) + int(jsonNum(um["thoughtsTokenCount"])),
				CacheReadTokens: int(jsonNum(um["cachedContentTokenCount"])),
			}
			delta := usageDelta(s.lastUsage, cur)
			s.lastUsage = cur
			if delta.Total() > 0 {
				s.pending = append(s.pending, agent.ModelEvent{Type: agent.ModelEventUsage, Usage: &delta})
			}
		}
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
	}
}

func usageDelta(prev, cur agent.Usage) agent.Usage {
	delta := agent.Usage{
		InputTokens:     cur.InputTokens - prev.InputTokens,
		OutputTokens:    cur.OutputTokens - prev.OutputTokens,
		CacheReadTokens: cur.CacheReadTokens - prev.CacheReadTokens,
	}
	if delta.InputTokens < 0 || delta.OutputTokens < 0 || delta.CacheReadTokens < 0 {
		return cur
	}
	return delta
}
