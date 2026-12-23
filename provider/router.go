package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/skoowoo/axle/agent"
)

// Router dispatches "provider/model" (and optional aliases) to registered providers.
type Router struct {
	mu              sync.RWMutex
	providers       map[string]agent.Provider
	aliases         map[string]string
	defaultProvider string
}

func NewRouter(defaultProvider string, providers ...agent.Provider) *Router {
	r := &Router{
		providers:       make(map[string]agent.Provider, len(providers)),
		aliases:         map[string]string{},
		defaultProvider: defaultProvider,
	}
	for _, p := range providers {
		if p != nil {
			r.providers[p.ID()] = p
		}
	}
	return r
}

func (r *Router) Register(p agent.Provider) {
	if p == nil {
		return
	}
	r.mu.Lock()
	r.providers[p.ID()] = p
	r.mu.Unlock()
}

func (r *Router) Alias(alias, target string) {
	r.mu.Lock()
	r.aliases[alias] = target
	r.mu.Unlock()
}

func (r *Router) ID() string { return "router" }

func (r *Router) Resolve(spec string) (agent.Provider, string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if target, ok := r.aliases[spec]; ok {
		spec = target
	}
	provID, modelID, ok := strings.Cut(spec, "/")
	if !ok {
		provID = r.defaultProvider
		modelID = spec
	}
	p, exists := r.providers[provID]
	if !exists {
		return nil, "", fmt.Errorf("axle: unknown provider %q (model %q)", provID, spec)
	}
	return p, modelID, nil
}

func (r *Router) Stream(ctx context.Context, req agent.ModelRequest) (agent.ModelStream, error) {
	p, modelID, err := r.Resolve(req.Model)
	if err != nil {
		return nil, err
	}
	req.Model = modelID
	return p.Stream(ctx, req)
}

func (r *Router) ListModels(ctx context.Context) ([]agent.ModelInfo, error) {
	r.mu.RLock()
	ids := make([]string, 0, len(r.providers))
	provs := make(map[string]agent.Provider, len(r.providers))
	for id, p := range r.providers {
		ids = append(ids, id)
		provs[id] = p
	}
	r.mu.RUnlock()

	sort.Strings(ids)
	results := make([][]agent.ModelInfo, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(idx int, provID string, p agent.Provider) {
			defer wg.Done()
			list, err := p.ListModels(ctx)
			if err != nil {
				return
			}
			for j := range list {
				if !strings.Contains(list[j].ID, "/") {
					list[j].ID = provID + "/" + list[j].ID
				}
				list[j].Provider = provID
			}
			results[idx] = list
		}(i, id, provs[id])
	}
	wg.Wait()

	var out []agent.ModelInfo
	for _, list := range results {
		out = append(out, list...)
	}
	return out, nil
}

func (r *Router) LookupModel(ctx context.Context, spec string) (agent.ModelInfo, bool) {
	models, err := r.ListModels(ctx)
	if err != nil {
		return agent.ModelInfo{}, false
	}
	for _, m := range models {
		if m.ID == spec {
			return m, true
		}
	}
	return agent.ModelInfo{}, false
}
