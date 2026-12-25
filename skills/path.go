package skills

import (
	"context"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// PathSource serves a host-selected set of on-disk skills by SKILL.md path.
type PathSource struct {
	skills []runtime.SkillMeta
}

// NewPathSource creates a SkillSource + SkillReader + SkillResourceLister for already discovered skills.
// Each SkillMeta.Path should point at that skill's SKILL.md file.
func NewPathSource(metas ...runtime.SkillMeta) *PathSource {
	out := make([]runtime.SkillMeta, 0, len(metas))
	seen := map[string]struct{}{}
	for _, meta := range metas {
		meta.Name = strings.TrimSpace(meta.Name)
		meta.Path = strings.TrimSpace(meta.Path)
		if meta.Name == "" {
			continue
		}
		if _, dup := seen[meta.Name]; dup {
			continue
		}
		seen[meta.Name] = struct{}{}
		out = append(out, meta)
	}
	return &PathSource{skills: out}
}

func (s *PathSource) List(_ context.Context) ([]runtime.SkillMeta, error) {
	out := make([]runtime.SkillMeta, len(s.skills))
	copy(out, s.skills)
	return out, nil
}

func (s *PathSource) find(name string) (runtime.SkillMeta, bool) {
	for _, sk := range s.skills {
		if sk.Name == name {
			return sk, true
		}
	}
	return runtime.SkillMeta{}, false
}

func (s *PathSource) LookupSkill(name string) (runtime.SkillMeta, bool) {
	return s.find(name)
}

func (s *PathSource) ReadSkill(_ context.Context, name, relPath string) (string, error) {
	target, ok := s.find(name)
	if !ok || target.Path == "" {
		return "", fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
	}
	return readLocalSkillFile(target.Path, relPath)
}

func (s *PathSource) ListSkillResources(_ context.Context, name string) ([]string, error) {
	target, ok := s.find(name)
	if !ok || target.Path == "" {
		return nil, fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
	}
	return listLocalSkillResources(target.Path)
}

var (
	_ runtime.SkillSource         = (*PathSource)(nil)
	_ runtime.SkillReader         = (*PathSource)(nil)
	_ runtime.SkillResourceLister = (*PathSource)(nil)
)
