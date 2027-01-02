package skill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

const maxSkillDescriptionRunes = 220

// FormatPromptSection formats a deduplicated skill catalog into the canonical
// <available_skills> static prompt section.
func FormatPromptSection(skills []Meta) string {
	if len(skills) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<available_skills>\n")
	sb.WriteString("Call load_skill with the skill name on demand when a task matches:\n")
	for _, sk := range skills {
		sb.WriteString("<skill>\n")
		fmt.Fprintf(&sb, "<name>%s</name>\n", escapeXMLInline(sk.Name))
		fmt.Fprintf(&sb, "<description>%s</description>\n", escapeXMLInline(truncateRunes(sk.Description, maxSkillDescriptionRunes)))
		if sk.Compatibility != "" {
			fmt.Fprintf(&sb, "<compatibility>%s</compatibility>\n", escapeXMLInline(sk.Compatibility))
		}
		sb.WriteString("</skill>\n")
	}
	sb.WriteString("</available_skills>")
	return sb.String()
}

// PromptSectionSource returns a lazy static-section loader that lists skills
// from sources and renders them via FormatPromptSection.
func PromptSectionSource(sources ...Source) func(ctx context.Context) (string, error) {
	var srcs []Source
	for _, s := range sources {
		if s != nil {
			srcs = append(srcs, s)
		}
	}
	if len(srcs) == 0 {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		list, err := List(ctx, srcs...)
		if err != nil {
			return "", err
		}
		return FormatPromptSection(list), nil
	}
}

// NewLoadSkillTool builds the read-only load_skill tool backed by one or more
// Source implementations. Returns nil if no sources are provided.
func NewLoadSkillTool(sources ...Source) runtime.Tool {
	var entries []Source
	for _, src := range sources {
		if src == nil {
			continue
		}
		entries = append(entries, src)
	}
	if len(entries) == 0 {
		return nil
	}
	return &loadSkillTool{entries: entries}
}

type loadSkillTool struct {
	entries []Source
}

func (t *loadSkillTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "load_skill",
		Description: "Load a skill's SKILL.md instructions or one of its companion resource files by name.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": {"type": "string", "description": "Name of the skill to load"},
				"path": {"type": "string", "description": "Optional relative path inside the skill directory (defaults to SKILL.md)"}
			},
			"required": ["name"]
		}`),
	}
}

func (t *loadSkillTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	if len(call.Input) > 0 {
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       "load_skill",
				Content:    fmt.Sprintf("invalid arguments: %v", err),
				IsError:    true,
			}, nil
		}
	}
	name := strings.TrimSpace(in.Name)
	relPath := strings.TrimSpace(in.Path)
	for _, src := range t.entries {
		content, err := src.ReadSkill(ctx, name, relPath)
		if err != nil {
			if errors.Is(err, ErrSkillNotFound) {
				continue
			}
			return runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       "load_skill",
				Content:    err.Error(),
				IsError:    true,
			}, nil
		}
		cleanRel, _ := normalizeSkillRelPath(relPath)
		if cleanRel == "SKILL.md" {
			content = formatLoadedSkill(ctx, src, name, content)
		}
		return runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       "load_skill",
			Content:    content,
		}, nil
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "load_skill",
		Content:    fmt.Sprintf("%v: %q", ErrSkillNotFound, name),
		IsError:    true,
	}, nil
}

// NewToolSource returns a runtime.ToolSource that exposes load_skill on demand
// whenever at least one skill is available from sources.
func NewToolSource(sources ...Source) runtime.ToolSource {
	loadTool := NewLoadSkillTool(sources...)
	srcs := make([]Source, 0, len(sources))
	for _, s := range sources {
		if s != nil {
			srcs = append(srcs, s)
		}
	}
	return &skillToolSource{
		sources: srcs,
		tool:    loadTool,
	}
}

type skillToolSource struct {
	sources []Source
	tool    runtime.Tool
}

type cachedSkillPresence interface {
	hasCachedSkills() (has bool, known bool)
}

func (s *skillToolSource) Tools(ctx context.Context, _ runtime.ToolSourceState) ([]runtime.Tool, error) {
	if s.tool == nil {
		return nil, nil
	}
	for _, src := range s.sources {
		if cp, ok := src.(cachedSkillPresence); ok {
			if has, known := cp.hasCachedSkills(); known {
				if has {
					return []runtime.Tool{s.tool}, nil
				}
				continue
			}
		}
		list, err := src.List(ctx)
		if err != nil {
			return nil, err
		}
		if len(list) > 0 {
			return []runtime.Tool{s.tool}, nil
		}
	}
	return nil, nil
}

func formatLoadedSkill(ctx context.Context, src Source, name, raw string) string {
	body := StripFrontmatter(raw)
	var meta Meta
	if lk, ok := src.(MetaLookup); ok {
		meta, _ = lk.LookupSkill(name)
	} else if list, err := src.List(ctx); err == nil {
		for _, sk := range list {
			if sk.Name == name {
				meta = sk
				break
			}
		}
	}
	var resources []string
	if rl, ok := src.(ResourceLister); ok {
		resources, _ = rl.ListSkillResources(ctx, name)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "<skill name=%q>\n", name)
	if meta.Path != "" {
		fmt.Fprintf(&sb, "Base directory: %s\n", filepath.Dir(meta.Path))
	}
	if len(meta.AllowedTools) > 0 {
		fmt.Fprintf(&sb, "Allowed tools: %s\n", strings.Join(meta.AllowedTools, ", "))
	}
	if len(resources) > 0 {
		fmt.Fprintf(&sb, "Companion files (load on demand via load_skill with name and path): %s\n", strings.Join(resources, ", "))
	}
	if meta.Path != "" || len(meta.AllowedTools) > 0 || len(resources) > 0 {
		sb.WriteString("\n")
	}
	sb.WriteString(body)
	if !strings.HasSuffix(body, "\n") && body != "" {
		sb.WriteString("\n")
	}
	sb.WriteString("</skill>")
	return sb.String()
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 1 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	cut := strings.TrimRight(string(runes[:maxRunes-1]), " ,;:-")
	return cut + "…"
}

func escapeXMLInline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}
