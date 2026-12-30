package skill

import (
	"context"
	"errors"
	"strings"
)

// ErrSkillNotFound is returned by Reader / ResourceLister when a skill does not
// exist in that source.
var ErrSkillNotFound = errors.New("skill not found")

// --- Ports ---

// Source enumerates available Agent Skills and loads their contents.
// List-only catalogs cannot enter the prompt: load_skill requires ReadSkill.
type Source interface {
	List(ctx context.Context) ([]Meta, error)
	ReadSkill(ctx context.Context, name, relPath string) (string, error)
}

// Reader serves SKILL.md and companion resources without requiring a local disk
// read tool.
type Reader interface {
	ReadSkill(ctx context.Context, name, relPath string) (string, error)
}

// ResourceLister enumerates relative companion resource paths inside a skill
// package (excluding SKILL.md).
type ResourceLister interface {
	ListSkillResources(ctx context.Context, name string) ([]string, error)
}

// MetaLookup returns cached metadata for a skill by name without rescanning
// underlying storage.
type MetaLookup interface {
	LookupSkill(name string) (Meta, bool)
}

// --- Metadata & Query Helpers ---

// Meta is the catalog entry for one Agent Skill (injected into the static
// prompt's <available_skills> index; SKILL.md and companion files load on demand).
type Meta struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	Path          string `json:"path,omitempty"`
	Compatibility string `json:"compatibility,omitempty"`
	// AllowedTools is display metadata from SKILL.md frontmatter; it does not
	// grant or restrict tools at runtime.
	AllowedTools []string          `json:"allowedTools,omitempty"`
	License      string            `json:"license,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// List collects and deduplicates skills across sources in order (first source wins).
func List(ctx context.Context, sources ...Source) ([]Meta, error) {
	seen := map[string]struct{}{}
	var out []Meta
	for _, src := range sources {
		if src == nil {
			continue
		}
		list, err := src.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, sk := range list {
			if _, dup := seen[sk.Name]; dup {
				continue
			}
			seen[sk.Name] = struct{}{}
			out = append(out, sk)
		}
	}
	return out, nil
}

// ListResources returns companion resource paths for name from the first source
// that can list them.
func ListResources(ctx context.Context, name string, sources ...Source) []string {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	for _, src := range sources {
		rl, ok := src.(ResourceLister)
		if !ok {
			continue
		}
		res, err := rl.ListSkillResources(ctx, name)
		if err == nil {
			return res
		}
		if errors.Is(err, ErrSkillNotFound) {
			continue
		}
		return nil
	}
	return nil
}
