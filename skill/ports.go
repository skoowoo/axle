package skill

import (
	"context"
	"errors"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// ErrSkillNotFound is returned by Reader / ResourceLister when a skill does not
// exist in that source.
var ErrSkillNotFound = errors.New("skill not found")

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
	LookupSkill(name string) (runtime.SkillMeta, bool)
}

// ListResources returns companion resource paths for name from the first source
// that can list them.
func ListResources(ctx context.Context, name string, sources ...runtime.SkillSource) []string {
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
