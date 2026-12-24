package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// PathSource serves a host-selected set of on-disk skills by SKILL.md path.
type PathSource struct {
	skills []runtime.SkillMeta
}

// NewPathSource creates a SkillSource + SkillReader for already discovered skills.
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

func (s *PathSource) ReadSkill(_ context.Context, name, relPath string) (string, error) {
	var target *runtime.SkillMeta
	for i := range s.skills {
		if s.skills[i].Name == name {
			target = &s.skills[i]
			break
		}
	}
	if target == nil || target.Path == "" {
		return "", fmt.Errorf("skill %q not found", name)
	}
	baseDir := filepath.Dir(target.Path)
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		realBase, err = filepath.Abs(baseDir)
		if err != nil {
			return "", err
		}
	}
	rel := strings.TrimSpace(relPath)
	if rel == "" {
		rel = "SKILL.md"
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("skill resource path %q must be relative", relPath)
	}
	joined := filepath.Join(realBase, filepath.Clean(rel))
	realTarget, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", err
	}
	relCheck, err := filepath.Rel(realBase, realTarget)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("skill resource path %q escapes skill directory", relPath)
	}
	data, err := os.ReadFile(realTarget)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

var (
	_ runtime.SkillSource = (*PathSource)(nil)
	_ runtime.SkillReader = (*PathSource)(nil)
)
