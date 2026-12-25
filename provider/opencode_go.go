package provider

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

const (
	DefaultOpenCodeGoBaseURL = "https://opencode.ai/inference/go"
	DefaultOpenCodeGoModel   = "kimi-k3"
	defaultOpenCodeUserAgent = "axle/dev"
)

// OpenCodeGoConfig configures the OpenCode Go subscription provider.
type OpenCodeGoConfig struct {
	APIKey    string
	BaseURL   string // defaults to https://opencode.ai/inference/go
	UserAgent string // defaults to axle/dev (OpenCode Go requires a non-generic User-Agent)
	Client    *http.Client
}

// NewOpenCodeGo creates an OpenCode Go provider ("opencode-go").
// It routes chat completions through the OpenAI-compatible Go gateway,
// discovers models via /v1/models, and attaches the required x-opencode-session
// and User-Agent headers.
func NewOpenCodeGo(cfg OpenCodeGoConfig) *HTTPProvider {
	base, chatPath, modelsPath := resolveOpenCodeGoEndpoints(cfg.BaseURL)
	ua := strings.TrimSpace(cfg.UserAgent)
	if ua == "" {
		ua = defaultOpenCodeUserAgent
	}
	return NewHTTPProvider(HTTPConfig{
		ID:           "opencode-go",
		BaseURL:      base,
		DefaultModel: DefaultOpenCodeGoModel,
		Headers:      map[string]string{"User-Agent": ua},
		Auth:         BearerAuth("opencode-go", cfg.APIKey),
		Codec: OpenCodeGoCodec{
			OpenAICodec: OpenAICodec{
				Dialect: OpenAIDialect{
					Path:                chatPath,
					MaxTokensField:      "max_tokens",
					IncludeStreamUsage:  true,
					SendReasoningEffort: true,
					SplitThinkTags:      true,
				},
			},
			ModelsPath: modelsPath,
		},
		HTTPClient: cfg.Client,
		Models: []runtime.ModelInfo{
			{ID: "kimi-k3", Provider: "opencode-go", Label: "Kimi K3", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "kimi-k3.1-pro", Provider: "opencode-go", Label: "Kimi K3.1 Pro", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "kimi-k3.2-flash", Provider: "opencode-go", Label: "Kimi K3.2 Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "glm-5.3", Provider: "opencode-go", Label: "GLM 5.3", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "glm-5.4", Provider: "opencode-go", Label: "GLM 5.4", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "minimax-m3", Provider: "opencode-go", Label: "MiniMax M3", ContextWindow: 200_000, Reasoning: true},
			{ID: "qwen3.8-max", Provider: "opencode-go", Label: "Qwen 3.8 Max", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			{ID: "qwen3.8-flash", Provider: "opencode-go", Label: "Qwen 3.8 Flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
		},
	})
}

func resolveOpenCodeGoEndpoints(rawBase string) (base, chatPath, modelsPath string) {
	base = strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if base == "" {
		base = DefaultOpenCodeGoBaseURL
	}
	if trimmed, ok := strings.CutSuffix(base, "/openai/v1"); ok {
		return trimmed, "/openai/v1/chat/completions", "/v1/models"
	}
	if strings.HasSuffix(base, "/v1") {
		return base, "/chat/completions", "/models"
	}
	return base, "/openai/v1/chat/completions", "/v1/models"
}

// OpenCodeGoCodec extends OpenAICodec with OpenCode Go's session header and
// enriched /v1/models catalog decoding.
type OpenCodeGoCodec struct {
	OpenAICodec
	ModelsPath string
}

func (c OpenCodeGoCodec) EncodeRequest(req runtime.ModelRequest) (EncodedRequest, error) {
	enc, err := c.OpenAICodec.EncodeRequest(req)
	if err != nil {
		return EncodedRequest{}, err
	}
	if enc.Headers == nil {
		enc.Headers = map[string]string{}
	}
	enc.Headers["x-opencode-session"] = formatOpenCodeSessionID(req.SessionID)
	return enc, nil
}

func (c OpenCodeGoCodec) EncodeListModels() EncodedRequest {
	path := c.ModelsPath
	if path == "" {
		path = "/v1/models"
	}
	return EncodedRequest{Method: http.MethodGet, Path: path}
}

func (c OpenCodeGoCodec) DecodeListModels(body []byte) ([]runtime.ModelInfo, error) {
	var doc struct {
		Data []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Type       string `json:"type"`
			Reasoning  bool   `json:"reasoning"`
			Limit      struct {
				Context int `json:"context"`
			} `json:"limit"`
			Modalities struct {
				Input []string `json:"input"`
			} `json:"modalities"`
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
		if typ := strings.TrimSpace(item.Type); typ != "" && typ != "chat" {
			continue
		}
		label := strings.TrimSpace(item.Name)
		if label == "" {
			label = id
		}
		out = append(out, runtime.ModelInfo{
			ID:            id,
			Label:         label,
			ContextWindow: item.Limit.Context,
			Vision:        slices.Contains(item.Modalities.Input, "image"),
			Reasoning:     item.Reasoning,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func formatOpenCodeSessionID(sessionID string) string {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return "ses_" + uuid.NewString()
	}
	if strings.HasPrefix(id, "ses_") {
		return id
	}
	return "ses_" + id
}
