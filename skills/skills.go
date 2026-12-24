package skills

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// DirSource discovers Agent Skills (SKILL.md) across one or more local directories,
// following symlinked skill directories safely and supporting SkillReader.
type DirSource struct {
	Dirs []string
}

func NewDirSource(dirs ...string) *DirSource {
	return &DirSource{Dirs: dirs}
}

func (s *DirSource) List(_ context.Context) ([]runtime.SkillMeta, error) {
	seenNames := map[string]struct{}{}
	var out []runtime.SkillMeta

	for _, dir := range s.Dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		visitedDirs := map[string]struct{}{}
		walkDirFollowSymlinks(dir, visitedDirs, func(filePath string) {
			data, err := os.ReadFile(filePath)
			if err != nil {
				return
			}
			meta, ok := parseFrontmatter(data, filePath)
			if !ok {
				return
			}
			if _, dup := seenNames[meta.Name]; dup {
				return
			}
			seenNames[meta.Name] = struct{}{}
			out = append(out, meta)
		})
	}
	return out, nil
}

// ReadSkill implements runtime.SkillReader so skills and their companion files
// (references/, scripts/, assets/) can be loaded without a workspace read tool.
func (s *DirSource) ReadSkill(ctx context.Context, name, relPath string) (string, error) {
	list, err := s.List(ctx)
	if err != nil {
		return "", err
	}
	var target *runtime.SkillMeta
	for i := range list {
		if list[i].Name == name {
			target = &list[i]
			break
		}
	}
	if target == nil || target.Path == "" {
		return "", fmt.Errorf("skill %q not found", name)
	}
	baseDir := filepath.Dir(target.Path)
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		realBase, _ = filepath.Abs(baseDir)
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

func walkDirFollowSymlinks(dir string, visited map[string]struct{}, onSkill func(path string)) {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		realDir, err = filepath.Abs(dir)
		if err != nil {
			return
		}
	}
	if _, seen := visited[realDir]; seen {
		return
	}
	visited[realDir] = struct{}{}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		full := filepath.Join(dir, entry.Name())
		isDir := entry.IsDir()
		if entry.Type()&fs.ModeSymlink != 0 {
			info, serr := os.Stat(full)
			if serr != nil {
				continue
			}
			isDir = info.IsDir()
		}
		if isDir {
			if entry.Name() == ".git" || entry.Name() == "node_modules" {
				continue
			}
			walkDirFollowSymlinks(full, visited, onSkill)
			continue
		}
		if entry.Name() == "SKILL.md" {
			onSkill(full)
		}
	}
}

// FSSource discovers and serves Agent Skills from any Go fs.FS (e.g. embed.FS).
type FSSource struct {
	FS   fs.FS
	Root string
}

// NewFSSource creates a SkillSource + SkillReader backed by fs.FS (such as //go:embed).
// Pass root "." to scan from the root of fsys.
func NewFSSource(fsys fs.FS, root string) *FSSource {
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	return &FSSource{FS: fsys, Root: path.Clean(root)}
}

func (s *FSSource) List(_ context.Context) ([]runtime.SkillMeta, error) {
	if s.FS == nil {
		return nil, nil
	}
	seen := map[string]struct{}{}
	var out []runtime.SkillMeta
	err := fs.WalkDir(s.FS, s.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "SKILL.md" {
			return nil
		}
		data, rerr := fs.ReadFile(s.FS, p)
		if rerr != nil {
			return nil
		}
		meta, ok := parseFrontmatter(data, "")
		if !ok {
			if dirName := path.Base(path.Dir(p)); dirName != "" && dirName != "." {
				meta.Name = dirName
				ok = true
			}
		}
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
	return out, err
}

func (s *FSSource) ReadSkill(_ context.Context, name, relPath string) (string, error) {
	if s.FS == nil {
		return "", errors.New("skill fs is nil")
	}
	var skillDir string
	_ = fs.WalkDir(s.FS, s.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "SKILL.md" || skillDir != "" {
			return nil
		}
		data, rerr := fs.ReadFile(s.FS, p)
		if rerr != nil {
			return nil
		}
		meta, ok := parseFrontmatter(data, "")
		if ok && meta.Name == name {
			skillDir = path.Dir(p)
			return fs.SkipAll
		}
		return nil
	})
	if skillDir == "" {
		return "", fmt.Errorf("skill %q not found", name)
	}
	rel := strings.TrimSpace(relPath)
	if rel == "" {
		rel = "SKILL.md"
	}
	cleanRel := path.Clean(strings.ReplaceAll(rel, "\\", "/"))
	if strings.HasPrefix(cleanRel, "/") || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
		return "", fmt.Errorf("skill resource path %q escapes skill directory", relPath)
	}
	target := path.Join(skillDir, cleanRel)
	data, err := fs.ReadFile(s.FS, target)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// StaticSkill defines an in-memory skill for code-first SDK integration (DB, API, tests).
type StaticSkill struct {
	Name         string
	Description  string
	Content      string
	AllowedTools []string
	License      string
	Metadata     map[string]string
	Resources    map[string]string // relative path -> content
}

// StaticSource serves in-memory skills via SkillSource + SkillReader.
type StaticSource struct {
	skills []StaticSkill
}

func NewStaticSource(items ...StaticSkill) *StaticSource {
	return &StaticSource{skills: append([]StaticSkill(nil), items...)}
}

func (s *StaticSource) List(_ context.Context) ([]runtime.SkillMeta, error) {
	out := make([]runtime.SkillMeta, 0, len(s.skills))
	for _, sk := range s.skills {
		out = append(out, runtime.SkillMeta{
			Name:         sk.Name,
			Description:  sk.Description,
			AllowedTools: sk.AllowedTools,
			License:      sk.License,
			Metadata:     sk.Metadata,
		})
	}
	return out, nil
}

func (s *StaticSource) ReadSkill(_ context.Context, name, relPath string) (string, error) {
	for _, sk := range s.skills {
		if sk.Name != name {
			continue
		}
		rel := strings.TrimSpace(relPath)
		if rel == "" || rel == "SKILL.md" {
			return sk.Content, nil
		}
		if content, ok := sk.Resources[rel]; ok {
			return content, nil
		}
		return "", fmt.Errorf("resource %q not found in skill %q", rel, name)
	}
	return "", fmt.Errorf("skill %q not found", name)
}

var (
	_ runtime.SkillSource = (*DirSource)(nil)
	_ runtime.SkillReader = (*DirSource)(nil)
	_ runtime.SkillSource = (*FSSource)(nil)
	_ runtime.SkillReader = (*FSSource)(nil)
	_ runtime.SkillSource = (*StaticSource)(nil)
	_ runtime.SkillReader = (*StaticSource)(nil)
)
