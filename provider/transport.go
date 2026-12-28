package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// AuthProvider supplies credentials dynamically (env, static key, OAuth refresh, KMS, etc.).
type AuthProvider interface {
	Apply(ctx context.Context, req *http.Request) error
}

type AuthFunc func(ctx context.Context, req *http.Request) error

func (f AuthFunc) Apply(ctx context.Context, req *http.Request) error { return f(ctx, req) }

func BearerAuth(providerID, key string) AuthProvider {
	return AuthFunc(func(_ context.Context, req *http.Request) error {
		if key == "" {
			return &APIError{Provider: providerID, Kind: ErrKindAuth, Message: "API key is not configured"}
		}
		req.Header.Set("Authorization", "Bearer "+key)
		return nil
	})
}

func OptionalBearerAuth(key string) AuthProvider {
	return AuthFunc(func(_ context.Context, req *http.Request) error {
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		return nil
	})
}

func HeaderAuth(providerID, header, key string) AuthProvider {
	return AuthFunc(func(_ context.Context, req *http.Request) error {
		if key == "" {
			return &APIError{Provider: providerID, Kind: ErrKindAuth, Message: "API key is not configured"}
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
	Auth         AuthProvider
	Codec        WireCodec
	HTTPClient   *http.Client
}

// HTTPProvider implements runtime.Provider by composing HTTPConfig + WireCodec + AuthProvider.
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
	method := enc.Method
	if method == "" {
		method = http.MethodGet
	}
	url := p.cfg.BaseURL + enc.Path
	if enc.Query != "" {
		url += "?" + enc.Query
	}
	httpReq, err := http.NewRequestWithContext(listCtx, method, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range p.cfg.Headers {
		httpReq.Header.Set(k, v)
	}
	for k, v := range enc.Headers {
		httpReq.Header.Set(k, v)
	}
	if p.cfg.Auth != nil {
		if err := p.cfg.Auth.Apply(listCtx, httpReq); err != nil {
			return nil, err
		}
	}

	resp, err := p.cfg.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, &APIError{Provider: p.cfg.ID, Kind: ErrKindNetwork, Message: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, classifyHTTPError(p.cfg.ID, resp.StatusCode, readErrorBody(resp.Body))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, &APIError{Provider: p.cfg.ID, Kind: ErrKindNetwork, Message: err.Error()}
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
	method := enc.Method
	if method == "" {
		method = http.MethodPost
	}
	url := p.cfg.BaseURL + enc.Path
	if enc.Query != "" {
		url += "?" + enc.Query
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(enc.Body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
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
		return nil, &APIError{Provider: p.cfg.ID, Kind: ErrKindNetwork, Message: err.Error()}
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, classifyHTTPError(p.cfg.ID, resp.StatusCode, readErrorBody(resp.Body))
	}
	return p.cfg.Codec.DecodeStream(resp.Body), nil
}
