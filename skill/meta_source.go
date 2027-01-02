package skill

import (
	"context"
	"fmt"
	"maps"
	"strings"
)

// MetaSource serves a host-selected set of on-disk skills by SKILL.md path.
type MetaSource struct {
	skills []Meta
}

var (
	_ Source         = (*MetaSource)(nil)
	_ ResourceLister = (*MetaSource)(nil)
	_ MetaLookup     = (*MetaSource)(nil)
)

// NewMetaSource creates a Source + ResourceLister for already discovered skills.
// Each Meta.Path should point at that skill's SKILL.md file.
func NewMetaSource(metas ...Meta) *MetaSource {
	out := make([]Meta, 0, len(metas))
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
	return &MetaSource{skills: out}
}

func (s *MetaSource) List(_ context.Context) ([]Meta, error) {
	out := make([]Meta, len(s.skills))
	for i, sk := range s.skills {
		cp := sk
		if len(sk.AllowedTools) > 0 {
			cp.AllowedTools = append([]string(nil), sk.AllowedTools...)
		}
		if len(sk.Metadata) > 0 {
			cp.Metadata = make(map[string]string, len(sk.Metadata))
			maps.Copy(cp.Metadata, sk.Metadata)
		}
		out[i] = cp
	}
	return out, nil
}

func (s *MetaSource) LookupSkill(name string) (Meta, bool) {
	return s.find(name)
}

func (s *MetaSource) ReadSkill(_ context.Context, name, relPath string) (string, error) {
	target, ok := s.find(name)
	if !ok || target.Path == "" {
		return "", fmt.Errorf("%w: %q", ErrSkillNotFound, name)
	}
	return readLocalSkillFile(target.Path, relPath)
}

func (s *MetaSource) ListSkillResources(_ context.Context, name string) ([]string, error) {
	target, ok := s.find(name)
	if !ok || target.Path == "" {
		return nil, fmt.Errorf("%w: %q", ErrSkillNotFound, name)
	}
	return listLocalSkillResources(target.Path)
}

func (s *MetaSource) find(name string) (Meta, bool) {
	for _, sk := range s.skills {
		if sk.Name == name {
			return sk, true
		}
	}
	return Meta{}, false
}
