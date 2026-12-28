package skill

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

type readerEntry struct {
	source runtime.SkillSource
	reader runtime.SkillReader
}

// NewLoadSkillTool builds the read-only load_skill tool backed by one or more
// SkillSource implementations that support runtime.SkillReader.
// Returns nil if none of the provided sources implement runtime.SkillReader.
func NewLoadSkillTool(sources ...runtime.SkillSource) runtime.Tool {
	var entries []readerEntry
	for _, src := range sources {
		if src == nil {
			continue
		}
		if r, ok := src.(runtime.SkillReader); ok {
			entries = append(entries, readerEntry{source: src, reader: r})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	type loadSkillIn struct {
		Name string `json:"name" jsonschema:"Name of the skill to load"`
		Path string `json:"path,omitempty" jsonschema:"Optional relative path inside the skill directory (defaults to SKILL.md)"`
	}
	return tool.NewFunc(
		"load_skill",
		"Load a skill's SKILL.md instructions or one of its companion resource files by name.",
		func(ctx context.Context, in loadSkillIn) (string, error) {
			name := strings.TrimSpace(in.Name)
			relPath := strings.TrimSpace(in.Path)
			for _, ent := range entries {
				content, err := ent.reader.ReadSkill(ctx, name, relPath)
				if err != nil {
					if errors.Is(err, runtime.ErrSkillNotFound) {
						continue
					}
					return "", err
				}
				cleanRel, _ := normalizeSkillRelPath(relPath)
				if cleanRel == "SKILL.md" {
					return formatLoadedSkill(ctx, ent.source, name, content), nil
				}
				return content, nil
			}
			return "", fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
		},
		tool.WithReadOnly(),
	)
}

// NewToolSource returns a runtime.ToolSource that exposes load_skill on demand
// whenever at least one skill is available from sources.
func NewToolSource(sources ...runtime.SkillSource) runtime.ToolSource {
	tool := NewLoadSkillTool(sources...)
	srcs := make([]runtime.SkillSource, 0, len(sources))
	for _, s := range sources {
		if s != nil {
			srcs = append(srcs, s)
		}
	}
	return &skillToolSource{
		sources: srcs,
		tool:    tool,
	}
}

type skillToolSource struct {
	sources []runtime.SkillSource
	tool    runtime.Tool
}

func (s *skillToolSource) Tools(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error) {
	if s.tool == nil {
		return nil, nil
	}
	if sc.HasSkills {
		return []runtime.Tool{s.tool}, nil
	}
	if sc.Step > 0 {
		// Inside the runtime loop, ToolSourceState.HasSkills is precomputed once per step.
		return nil, nil
	}
	for _, src := range s.sources {
		list, err := src.List(ctx)
		if err == nil && len(list) > 0 {
			return []runtime.Tool{s.tool}, nil
		}
	}
	return nil, nil
}

func formatLoadedSkill(ctx context.Context, src runtime.SkillSource, name, raw string) string {
	body := StripFrontmatter(raw)
	var meta runtime.SkillMeta
	if lk, ok := src.(runtime.SkillMetaLookup); ok {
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
	if rl, ok := src.(runtime.SkillResourceLister); ok {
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
