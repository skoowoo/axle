package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func (s *Server) applyConfigOptions(cfg *SessionConfig, opts []configOptionIn, initial bool) error {
	seen := map[string]struct{}{}
	for _, opt := range opts {
		if opt.ConfigID == "" {
			if initial {
				return fmt.Errorf("configId is required")
			}
			continue
		}
		if _, ok := seen[opt.ConfigID]; ok {
			return fmt.Errorf("duplicate configId %q", opt.ConfigID)
		}
		seen[opt.ConfigID] = struct{}{}
		value := configValue(opt)
		switch opt.ConfigID {
		case "model":
			if value != "" {
				cfg.Model = value
			}
		case "reasoning":
			if value != "" {
				cfg.Reasoning = runtime.ReasoningEffort(value)
			}
		case "mode", "permissionMode":
			if value == "" {
				continue
			}
			parsed, ok := permission.ParseMode(value)
			if ok {
				cfg.PermissionMode = parsed
			} else if !initial {
				return fmt.Errorf("unknown mode %q", value)
			}
		default:
			if !initial {
				return fmt.Errorf("unknown configId %q", opt.ConfigID)
			}
		}
	}
	return nil
}

func configValue(opt configOptionIn) string {
	if len(opt.Value) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(opt.Value, &s); err == nil {
		return s
	}
	return strings.Trim(string(opt.Value), `"`)
}

func (s *Server) configOptions(ctx context.Context, cfg SessionConfig) []map[string]any {
	mode := cfg.PermissionMode
	if mode == "" {
		mode = permission.ModeStandard
	}
	reasoning := string(cfg.Reasoning)
	if reasoning == "" {
		reasoning = string(runtime.ReasoningDefault)
	}
	opts := []map[string]any{
		selectOption("mode", "Permission mode", "mode", string(mode), [][2]string{
			{string(permission.ModeReadOnly), "Read-only"},
			{string(permission.ModeSupervised), "Supervised"},
			{string(permission.ModeStandard), "Standard"},
			{string(permission.ModePermissive), "Permissive"},
		}),
		selectOption("reasoning", "Reasoning", "thought_level", reasoning, [][2]string{
			{string(runtime.ReasoningDefault), "Default"},
			{string(runtime.ReasoningOff), "Off"},
			{string(runtime.ReasoningMinimal), "Minimal"},
			{string(runtime.ReasoningLow), "Low"},
			{string(runtime.ReasoningMedium), "Medium"},
			{string(runtime.ReasoningHigh), "High"},
			{string(runtime.ReasoningXHigh), "XHigh"},
			{string(runtime.ReasoningMax), "Max"},
		}),
	}
	models := s.listModels(ctx)
	if cfg.Model != "" || len(models) > 0 {
		choices := make([][2]string, 0, len(models)+1)
		seen := map[string]struct{}{}
		if cfg.Model != "" {
			choices = append(choices, [2]string{cfg.Model, cfg.Model})
			seen[cfg.Model] = struct{}{}
		}
		for _, m := range models {
			if m.ID == "" {
				continue
			}
			if _, ok := seen[m.ID]; ok {
				continue
			}
			label := m.Label
			if label == "" {
				label = m.ID
			}
			choices = append(choices, [2]string{m.ID, label})
			seen[m.ID] = struct{}{}
		}
		current := cfg.Model
		if current == "" && len(choices) > 0 {
			current = choices[0][0]
		}
		if current != "" {
			opts = append([]map[string]any{selectOption("model", "Model", "model", current, choices)}, opts...)
		}
	}
	return opts
}

func selectOption(id, name, category, current string, choices [][2]string) map[string]any {
	options := make([]map[string]string, 0, len(choices))
	for _, c := range choices {
		options = append(options, map[string]string{"value": c[0], "name": c[1]})
	}
	return map[string]any{
		"id":           id,
		"name":         name,
		"category":     category,
		"type":         "select",
		"currentValue": current,
		"options":      options,
	}
}

func (s *Server) listModels(ctx context.Context) []runtime.ModelInfo {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	if s.cachedModels != nil {
		return s.cachedModels
	}
	if s.models == nil {
		s.cachedModels = []runtime.ModelInfo{}
		return s.cachedModels
	}
	list, err := s.models(ctx)
	if err != nil || list == nil {
		s.cachedModels = []runtime.ModelInfo{}
		return s.cachedModels
	}
	s.cachedModels = list
	return s.cachedModels
}
