package runtime

import (
	"context"
	"errors"
)

// ErrSkillNotFound is returned by SkillReader / SkillResourceLister when a skill
// does not exist in that source.
var ErrSkillNotFound = errors.New("skill not found")

type SkillMeta struct {
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	Path          string            `json:"path,omitempty"`
	Compatibility string            `json:"compatibility,omitempty"`
	AllowedTools  []string          `json:"allowedTools,omitempty"`
	License       string            `json:"license,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

type SkillSource interface {
	List(ctx context.Context) ([]SkillMeta, error)
}

// SkillReader is an optional SkillSource extension that serves SKILL.md and
// companion resources without requiring a local disk read tool.
type SkillReader interface {
	ReadSkill(ctx context.Context, name, relPath string) (string, error)
}

// SkillResourceLister is an optional SkillSource extension that enumerates relative
// companion resource paths inside a skill package (excluding SKILL.md).
type SkillResourceLister interface {
	ListSkillResources(ctx context.Context, name string) ([]string, error)
}

// SkillMetaLookup is an optional SkillSource extension that returns cached metadata
// for a skill by name without rescanning underlying storage.
type SkillMetaLookup interface {
	LookupSkill(name string) (SkillMeta, bool)
}
