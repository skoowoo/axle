package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

func NewGemini(cfg GeminiConfig) *HTTPProvider {
	base := cfg.BaseURL
	if base == "" {
		base = "https://generativelanguage.googleapis.com/v1beta"
	}
	return NewHTTPProvider(HTTPConfig{
		ID:           "google",
		BaseURL:      base,
		DefaultModel: "gemini-2.5-pro",
		Auth:         HeaderAuth("google", "x-goog-api-key", cfg.APIKey),
		Codec:        GeminiCodec{},
		HTTPClient:   cfg.Client,
		Models:       geminiPresetModels,
	})
}

type GeminiCodec struct{}

func (GeminiCodec) EncodeRequest(req runtime.ModelRequest) (EncodedRequest, error) {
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

func (GeminiCodec) DecodeStream(body io.ReadCloser) runtime.ModelStream {
	return &geminiStream{
		body: body,
		sse:  newSSEScanner(body),
	}
}

func (GeminiCodec) EncodeListModels() EncodedRequest {
	return EncodedRequest{Method: "GET", Path: "/models", Query: "pageSize=100"}
}

func (GeminiCodec) DecodeListModels(body []byte) ([]runtime.ModelInfo, error) {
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
	var out []runtime.ModelInfo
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
		out = append(out, runtime.ModelInfo{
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
	defs := extractSchemaDefs(parsed)
	return cleanGeminiNode(parsed, defs, map[string]bool{})
}

func extractSchemaDefs(root any) map[string]any {
	m, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	defs := map[string]any{}
	for _, key := range []string{"$defs", "definitions"} {
		if sub, ok := m[key].(map[string]any); ok {
			for name, def := range sub {
				defs["#/"+key+"/"+name] = def
			}
		}
	}
	return defs
}

func cleanGeminiNode(v any, defs map[string]any, visiting map[string]bool) any {
	switch x := v.(type) {
	case map[string]any:
		if ref, ok := x["$ref"].(string); ok && len(defs) > 0 {
			if target, found := defs[ref]; found && !visiting[ref] {
				visiting[ref] = true
				resolved := cleanGeminiNode(target, defs, visiting)
				delete(visiting, ref)
				return resolved
			}
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			switch k {
			case "$schema", "$id", "$ref", "additionalProperties", "default", "title", "$defs", "definitions", "examples":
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
				out[k] = cleanGeminiNode(val, defs, visiting)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cleanGeminiNode(item, defs, visiting)
		}
		return out
	default:
		return v
	}
}

func allowGeminiSignature(provider string) bool {
	return provider == "" || provider == "google"
}

func buildGeminiContents(msgs []runtime.Message) []map[string]any {
	var out []map[string]any
	for _, m := range msgs {
		role := "user"
		if m.Role == runtime.RoleAssistant {
			role = "model"
		}
		var parts []map[string]any
		for _, b := range m.Blocks {
			switch b.Type {
			case runtime.BlockText:
				if b.Text != "" {
					part := map[string]any{"text": b.Text}
					if b.Signature != "" && allowGeminiSignature(b.SignatureProvider) {
						part["thoughtSignature"] = b.Signature
					}
					parts = append(parts, part)
				}
			case runtime.BlockThought:
				if b.Thought != "" || (b.Signature != "" && allowGeminiSignature(b.SignatureProvider)) {
					part := map[string]any{"text": b.Thought, "thought": true}
					if b.Signature != "" && allowGeminiSignature(b.SignatureProvider) {
						part["thoughtSignature"] = b.Signature
					}
					parts = append(parts, part)
				}
			case runtime.BlockImage:
				if b.ImageData != "" {
					parts = append(parts, map[string]any{
						"inlineData": map[string]string{
							"mimeType": b.MimeType,
							"data":     b.ImageData,
						},
					})
				}
			case runtime.BlockToolCall:
				if b.ToolCall != nil {
					part := map[string]any{
						"functionCall": map[string]any{
							"name": b.ToolCall.Name,
							"args": decodeJSONObject(b.ToolCall.Input),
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
			case runtime.BlockToolResult:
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
							if tb.Type == runtime.BlockImage && tb.ImageData != "" {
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

func geminiThinkingBudget(r runtime.ReasoningEffort) int {
	switch r {
	case runtime.ReasoningNone:
		return 0
	case runtime.ReasoningLow:
		return 2048
	case runtime.ReasoningMedium:
		return 4096
	case runtime.ReasoningHigh:
		return 8192
	case runtime.ReasoningMax:
		return 16384
	default:
		return -1
	}
}

type geminiStream struct {
	body    io.ReadCloser
	sse     *sseScanner
	pending []runtime.ModelEvent
	usage   usageWatermarks
}

func (s *geminiStream) Close() error { return s.body.Close() }

type geminiSSEChunk struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
	Candidates []struct {
		Content *struct {
			Parts []struct {
				Text              string `json:"text"`
				Thought           bool   `json:"thought"`
				ThoughtSignature  string `json:"thoughtSignature"`
				ThoughtSignature2 string `json:"thought_signature"`
				FunctionCall      *struct {
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
}

func (s *geminiStream) Next() (runtime.ModelEvent, error) {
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
		if raw.Data == "" {
			continue
		}
		var doc geminiSSEChunk
		if json.Unmarshal([]byte(raw.Data), &doc) != nil {
			continue
		}
		if doc.Error != nil {
			return runtime.ModelEvent{}, classifyStreamError("google", doc.Error.Code, doc.Error.Status, doc.Error.Message)
		}
		if len(doc.Candidates) > 0 {
			cand := doc.Candidates[0]
			if cand.Content != nil {
				for _, p := range cand.Content.Parts {
					sig := p.ThoughtSignature
					if sig == "" {
						sig = p.ThoughtSignature2
					}
					if p.Text != "" || sig != "" {
						if p.Thought || (p.Text == "" && sig != "" && p.FunctionCall == nil) {
							s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventThoughtDelta, Delta: p.Text, Signature: sig})
						} else if p.Text != "" {
							s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventTextDelta, Delta: p.Text, Signature: sig})
						}
					}
					if p.FunctionCall != nil {
						args := p.FunctionCall.Args
						if len(args) == 0 {
							args = json.RawMessage("{}")
						}
						s.pending = append(s.pending, runtime.ModelEvent{
							Type:      runtime.ModelEventToolCall,
							Signature: sig,
							ToolCall: &runtime.ToolCall{
								ID:    uuid.NewString(),
								Name:  p.FunctionCall.Name,
								Input: args,
							},
						})
					}
				}
			}
			if cand.FinishReason != "" {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventDone, StopReason: strings.ToLower(cand.FinishReason)})
			}
		}
		if doc.UsageMetadata != nil {
			cur := runtime.Usage{
				InputTokens:     doc.UsageMetadata.PromptTokenCount,
				OutputTokens:    doc.UsageMetadata.CandidatesTokenCount + doc.UsageMetadata.ThoughtsTokenCount,
				CacheReadTokens: doc.UsageMetadata.CachedContentTokenCount,
			}
			if delta, has := s.usage.delta(cur); has {
				s.pending = append(s.pending, runtime.ModelEvent{Type: runtime.ModelEventUsage, Usage: &delta})
			}
		}
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
	}
}
