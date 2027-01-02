package llmprovider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// Auth supplies credentials dynamically (env, static key, OAuth refresh, KMS, etc.).
type Auth interface {
	Apply(ctx context.Context, req *http.Request) error
}

type AuthFunc func(ctx context.Context, req *http.Request) error

func (f AuthFunc) Apply(ctx context.Context, req *http.Request) error { return f(ctx, req) }

func BearerAuth(providerID, key string) Auth {
	return AuthFunc(func(_ context.Context, req *http.Request) error {
		if key == "" {
			return &APIError{Provider: providerID, Kind: runtime.ErrKindAuth, Message: "API key is not configured"}
		}
		req.Header.Set("Authorization", "Bearer "+key)
		return nil
	})
}

func OptionalBearerAuth(key string) Auth {
	return AuthFunc(func(_ context.Context, req *http.Request) error {
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		return nil
	})
}

func HeaderAuth(providerID, header, key string) Auth {
	return AuthFunc(func(_ context.Context, req *http.Request) error {
		if key == "" {
			return &APIError{Provider: providerID, Kind: runtime.ErrKindAuth, Message: "API key is not configured"}
		}
		req.Header.Set(header, key)
		return nil
	})
}

type EncodedRequest struct {
	Method  string
	Path    string // relative to BaseURL
	Query   string
	Headers map[string]string
	Body    []byte
}

// WireCodec abstracts protocol serialization/deserialization so providers share the HTTP/SSE transport.
type WireCodec interface {
	EncodeRequest(req runtime.ModelRequest) (EncodedRequest, error)
	DecodeStream(body io.ReadCloser) runtime.ModelStream
}

// ModelListCodec is an optional WireCodec extension for live model discovery.
type ModelListCodec interface {
	EncodeListModels() EncodedRequest
	DecodeListModels(body []byte) ([]runtime.ModelInfo, error)
}

type HTTPConfig struct {
	ID           string
	BaseURL      string
	DefaultModel string
	Headers      map[string]string
	Models       []runtime.ModelInfo
	Auth         Auth
	Codec        WireCodec
	HTTPClient   *http.Client
}

// HTTPProvider implements runtime.LLMProvider by composing HTTPConfig + WireCodec + Auth.
type HTTPProvider struct {
	cfg HTTPConfig
}

func defaultHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 180 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
		},
	}
}

func NewHTTPProvider(cfg HTTPConfig) *HTTPProvider {
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = defaultHTTPClient()
	}
	return &HTTPProvider{cfg: cfg}
}

func (p *HTTPProvider) ID() string { return p.cfg.ID }

// PresetModels returns statically known model metadata without making network requests.
func (p *HTTPProvider) PresetModels() []runtime.ModelInfo {
	out := make([]runtime.ModelInfo, len(p.cfg.Models))
	copy(out, p.cfg.Models)
	return out
}

// ListModels returns live models merged with static presets, falling back to
// PresetModels on network or authentication failures so callers like TUI startup never fail.
func (p *HTTPProvider) ListModels(ctx context.Context) ([]runtime.ModelInfo, error) {
	models, err := p.FetchModels(ctx)
	if err != nil {
		return p.PresetModels(), nil
	}
	return models, nil
}

// FetchModels queries the provider's live model catalog and merges it with PresetModels.
// Unlike ListModels, it surfaces authentication, HTTP, and network errors to the caller.
func (p *HTTPProvider) FetchModels(ctx context.Context) ([]runtime.ModelInfo, error) {
	fallback := p.PresetModels()

	lister, ok := p.cfg.Codec.(ModelListCodec)
	if !ok {
		return fallback, nil
	}

	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	enc := lister.EncodeListModels()
	resp, err := p.doRequest(listCtx, enc, http.MethodGet, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		if errors.Is(listCtx.Err(), context.Canceled) {
			return nil, listCtx.Err()
		}
		return nil, &APIError{Provider: p.cfg.ID, Kind: runtime.ErrKindNetwork, Message: err.Error(), Cause: err}
	}
	live, err := lister.DecodeListModels(body)
	if err != nil {
		return nil, err
	}
	if len(live) == 0 {
		return fallback, nil
	}

	known := make(map[string]runtime.ModelInfo, len(fallback))
	for _, m := range fallback {
		known[m.ID] = m
	}
	seen := make(map[string]bool, len(live)+len(fallback))
	for i := range live {
		live[i].Provider = p.cfg.ID
		k, ok := known[live[i].ID]
		if !ok {
			k, ok = lookupKnownPresetModel(live[i].ID)
		}
		if ok {
			if live[i].Label == "" || live[i].Label == live[i].ID {
				live[i].Label = k.Label
			}
			if live[i].ContextWindow == 0 {
				live[i].ContextWindow = k.ContextWindow
			}
			live[i].Vision = live[i].Vision || k.Vision
			live[i].Reasoning = live[i].Reasoning || k.Reasoning
		}
		if live[i].Label == "" {
			live[i].Label = live[i].ID
		}
		seen[live[i].ID] = true
	}
	for _, m := range fallback {
		if !seen[m.ID] {
			live = append(live, m)
		}
	}
	return live, nil
}

func (p *HTTPProvider) Stream(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	if req.Model == "" || req.Model == "default" {
		req.Model = p.cfg.DefaultModel
	}
	enc, err := p.cfg.Codec.EncodeRequest(req)
	if err != nil {
		return nil, err
	}
	resp, err := p.doRequest(ctx, enc, http.MethodPost, "application/json")
	if err != nil {
		return nil, err
	}
	return p.cfg.Codec.DecodeStream(resp.Body), nil
}

func (p *HTTPProvider) doRequest(ctx context.Context, enc EncodedRequest, defaultMethod, contentType string) (*http.Response, error) {
	method := enc.Method
	if method == "" {
		method = defaultMethod
	}
	url := p.cfg.BaseURL + enc.Path
	if enc.Query != "" {
		url += "?" + enc.Query
	}
	var body io.Reader
	if len(enc.Body) > 0 {
		body = bytes.NewReader(enc.Body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		httpReq.Header.Set("Content-Type", contentType)
	}
	for k, v := range p.cfg.Headers {
		httpReq.Header.Set(k, v)
	}
	for k, v := range enc.Headers {
		httpReq.Header.Set(k, v)
	}
	if p.cfg.Auth != nil {
		if err := p.cfg.Auth.Apply(ctx, httpReq); err != nil {
			return nil, err
		}
	}
	resp, err := p.cfg.HTTPClient.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, &APIError{Provider: p.cfg.ID, Kind: runtime.ErrKindNetwork, Message: err.Error(), Cause: err}
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, classifyHTTPError(p.cfg.ID, resp.StatusCode, readErrorBody(resp.Body))
	}
	return resp, nil
}
