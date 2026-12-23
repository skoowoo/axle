package skills

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agent"
)

// DirSource discovers Agent Skills (SKILL.md) across one or more directories.
type DirSource struct {
	Dirs []string
}

func NewDirSource(dirs ...string) *DirSource {
	return &DirSource{Dirs: dirs}
}

func (s *DirSource) List(_ context.Context) ([]agent.SkillMeta, error) {
	seen := map[string]struct{}{}
	var out []agent.SkillMeta
	for _, dir := range s.Dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Name() != "SKILL.md" {
				return nil
			}
			meta, ok := parseSkillFrontmatter(path)
			if !ok {
				return nil
			}
			if _, dup := seen[meta.Name]; dup {
				return nil
			}
			seen[meta.Name] = struct{}{}
			out = append(out, meta)
			return nil
		})
	}
	return out, nil
}

func parseSkillFrontmatter(path string) (agent.SkillMeta, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return agent.SkillMeta{}, false
	}
	text := string(data)
	if !strings.HasPrefix(text, "---") {
		return agent.SkillMeta{}, false
	}
	rest := strings.TrimPrefix(text, "---")
	rest = strings.TrimLeft(rest, "\r\n")
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return agent.SkillMeta{}, false
	}

	var name, desc string
	for _, line := range strings.Split(rest[:idx], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "name":
			name = v
		case "description":
			desc = v
		}
	}
	if name == "" {
		name = filepath.Base(filepath.Dir(path))
	}
	return agent.SkillMeta{
		Name:        name,
		Description: desc,
		Path:        path,
	}, true
}
