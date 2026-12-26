package skill

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/skoowoo/axle/runtime"
)

const (
	// MaxSkillFileBytes bounds single-file reads in ReadSkill to prevent accidental OOM
	// if a model requests a large binary asset under a skill directory.
	MaxSkillFileBytes = 1 << 20 // 1 MiB

	maxListedResources = 64
)

// DirSource discovers Agent Skills (SKILL.md) across one or more local directories,
// following symlinked skill directories safely and supporting SkillReader and SkillResourceLister.
type DirSource struct {
	Dirs []string

	mu    sync.RWMutex
	index map[string]runtime.SkillMeta
}

func NewDirSource(dirs ...string) *DirSource {
	return &DirSource{Dirs: dirs}
}

func (s *DirSource) List(_ context.Context) ([]runtime.SkillMeta, error) {
	seenNames := map[string]struct{}{}
	idx := make(map[string]runtime.SkillMeta)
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
			data, err := readBoundedFile(filePath, MaxSkillFileBytes)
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
			idx[meta.Name] = meta
			out = append(out, meta)
		})
	}

	s.mu.Lock()
	s.index = idx
	s.mu.Unlock()
	return out, nil
}

func (s *DirSource) lookup(ctx context.Context, name string) (runtime.SkillMeta, bool, error) {
	s.mu.RLock()
	if s.index != nil {
		meta, ok := s.index[name]
		s.mu.RUnlock()
		if ok {
			return meta, true, nil
		}
	} else {
		s.mu.RUnlock()
	}

	if _, err := s.List(ctx); err != nil {
		return runtime.SkillMeta{}, false, err
	}
	s.mu.RLock()
	meta, ok := s.index[name]
	s.mu.RUnlock()
	return meta, ok, nil
}

// LookupSkill returns cached metadata for name without rescanning disk.
func (s *DirSource) LookupSkill(name string) (runtime.SkillMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.index == nil {
		return runtime.SkillMeta{}, false
	}
	meta, ok := s.index[name]
	return meta, ok
}

// ReadSkill implements runtime.SkillReader so skills and their companion files
// (references/, scripts/, assets/) can be loaded without a workspace read tool.
func (s *DirSource) ReadSkill(ctx context.Context, name, relPath string) (string, error) {
	target, ok, err := s.lookup(ctx, name)
	if err != nil {
		return "", err
	}
	if !ok || target.Path == "" {
		return "", fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
	}
	return readLocalSkillFile(target.Path, relPath)
}

// ListSkillResources implements runtime.SkillResourceLister.
func (s *DirSource) ListSkillResources(ctx context.Context, name string) ([]string, error) {
	target, ok, err := s.lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ok || target.Path == "" {
		return nil, fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
	}
	return listLocalSkillResources(target.Path)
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
	// If this directory itself is a skill package (contains SKILL.md), emit it and
	// stop descending so we never walk scripts/, references/, or assets/ subdirectories.
	for _, entry := range entries {
		if entry.Name() != "SKILL.md" {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		isDir := entry.IsDir()
		if entry.Type()&fs.ModeSymlink != 0 {
			info, serr := os.Stat(full)
			if serr != nil {
				continue
			}
			isDir = info.IsDir()
		}
		if !isDir {
			onSkill(full)
			return
		}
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
		}
	}
}

// FSSource discovers and serves Agent Skills from any Go fs.FS (e.g. embed.FS).
type FSSource struct {
	FS   fs.FS
	Root string

	mu      sync.RWMutex
	entries []fsSkillEntry
	scanned bool
}

// NewFSSource creates a SkillSource + SkillReader + SkillResourceLister backed by fs.FS (such as //go:embed).
// Pass root "." to scan from the root of fsys.
func NewFSSource(fsys fs.FS, root string) *FSSource {
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	return &FSSource{FS: fsys, Root: path.Clean(root)}
}

type fsSkillEntry struct {
	meta runtime.SkillMeta
	dir  string
}

func (s *FSSource) scan() ([]fsSkillEntry, error) {
	if s.FS == nil {
		return nil, nil
	}
	seen := map[string]struct{}{}
	var out []fsSkillEntry
	err := fs.WalkDir(s.FS, s.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != s.Root && (d.Name() == ".git" || d.Name() == "node_modules") {
				return fs.SkipDir
			}
			skillMD := path.Join(p, "SKILL.md")
			if info, serr := fs.Stat(s.FS, skillMD); serr == nil && !info.IsDir() {
				data, rerr := readBoundedFSFile(s.FS, skillMD, MaxSkillFileBytes)
				if rerr == nil {
					if meta, ok := parseFrontmatter(data, skillMD); ok {
						meta.Path = "" // fs.FS skills do not live on the host disk
						if _, dup := seen[meta.Name]; !dup {
							seen[meta.Name] = struct{}{}
							out = append(out, fsSkillEntry{meta: meta, dir: p})
						}
					}
				}
				return fs.SkipDir
			}
		}
		return nil
	})
	if err == nil {
		s.mu.Lock()
		s.entries = out
		s.scanned = true
		s.mu.Unlock()
	}
	return out, err
}

func (s *FSSource) cachedEntries() ([]fsSkillEntry, error) {
	s.mu.RLock()
	if s.scanned {
		entries := s.entries
		s.mu.RUnlock()
		return entries, nil
	}
	s.mu.RUnlock()
	return s.scan()
}

func (s *FSSource) List(_ context.Context) ([]runtime.SkillMeta, error) {
	entries, err := s.scan()
	if err != nil {
		return nil, err
	}
	out := make([]runtime.SkillMeta, len(entries))
	for i, e := range entries {
		out[i] = e.meta
	}
	return out, nil
}

// LookupSkill implements runtime.SkillMetaLookup for FSSource.
func (s *FSSource) LookupSkill(name string) (runtime.SkillMeta, bool) {
	entries, err := s.cachedEntries()
	if err != nil {
		return runtime.SkillMeta{}, false
	}
	for _, e := range entries {
		if e.meta.Name == name {
			return e.meta, true
		}
	}
	return runtime.SkillMeta{}, false
}

func (s *FSSource) findDir(name string) (string, error) {
	if s.FS == nil {
		return "", errors.New("skill fs is nil")
	}
	entries, err := s.cachedEntries()
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.meta.Name == name {
			return e.dir, nil
		}
	}
	return "", fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
}

func (s *FSSource) ReadSkill(_ context.Context, name, relPath string) (string, error) {
	skillDir, err := s.findDir(name)
	if err != nil {
		return "", err
	}
	cleanRel, err := normalizeSkillRelPath(relPath)
	if err != nil {
		return "", err
	}
	target := path.Join(skillDir, cleanRel)
	data, err := readBoundedFSFile(s.FS, target, MaxSkillFileBytes)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *FSSource) ListSkillResources(_ context.Context, name string) ([]string, error) {
	skillDir, err := s.findDir(name)
	if err != nil {
		return nil, err
	}
	var out []string
	_ = fs.WalkDir(s.FS, skillDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != skillDir && (d.Name() == ".git" || d.Name() == "node_modules") {
				return fs.SkipDir
			}
			return nil
		}
		rel := strings.TrimPrefix(p, skillDir+"/")
		if skillDir == "." {
			rel = p
		}
		if rel == "" || rel == "SKILL.md" {
			return nil
		}
		out = append(out, rel)
		if len(out) >= maxListedResources {
			return fs.SkipAll
		}
		return nil
	})
	sort.Strings(out)
	return out, nil
}

// StaticSkill defines an in-memory skill for code-first SDK integration (DB, API, tests).
type StaticSkill struct {
	Name          string
	Description   string
	Compatibility string
	Content       string
	AllowedTools  []string
	License       string
	Metadata      map[string]string
	Resources     map[string]string // relative path -> content
}

// StaticSource serves in-memory skills via SkillSource + SkillReader + SkillResourceLister.
type StaticSource struct {
	skills []StaticSkill
}

func NewStaticSource(items ...StaticSkill) *StaticSource {
	seen := make(map[string]struct{}, len(items))
	out := make([]StaticSkill, 0, len(items))
	for _, sk := range items {
		sk.Name = strings.TrimSpace(sk.Name)
		if sk.Name == "" {
			continue
		}
		if _, dup := seen[sk.Name]; dup {
			continue
		}
		seen[sk.Name] = struct{}{}
		if len(sk.Resources) > 0 {
			norm := make(map[string]string, len(sk.Resources))
			for k, v := range sk.Resources {
				if clean, err := normalizeSkillRelPath(k); err == nil {
					norm[clean] = v
				}
			}
			sk.Resources = norm
		}
		out = append(out, sk)
	}
	return &StaticSource{skills: out}
}

func (s *StaticSource) List(_ context.Context) ([]runtime.SkillMeta, error) {
	out := make([]runtime.SkillMeta, 0, len(s.skills))
	for _, sk := range s.skills {
		out = append(out, runtime.SkillMeta{
			Name:          sk.Name,
			Description:   strings.TrimSpace(sk.Description),
			Compatibility: strings.TrimSpace(sk.Compatibility),
			AllowedTools:  append([]string(nil), sk.AllowedTools...),
			License:       strings.TrimSpace(sk.License),
			Metadata:      maps.Clone(sk.Metadata),
		})
	}
	return out, nil
}

func (s *StaticSource) LookupSkill(name string) (runtime.SkillMeta, bool) {
	for _, sk := range s.skills {
		if sk.Name == name {
			return runtime.SkillMeta{
				Name:          sk.Name,
				Description:   strings.TrimSpace(sk.Description),
				Compatibility: strings.TrimSpace(sk.Compatibility),
				AllowedTools:  append([]string(nil), sk.AllowedTools...),
				License:       strings.TrimSpace(sk.License),
				Metadata:      maps.Clone(sk.Metadata),
			}, true
		}
	}
	return runtime.SkillMeta{}, false
}

func (s *StaticSource) ReadSkill(_ context.Context, name, relPath string) (string, error) {
	cleanRel, err := normalizeSkillRelPath(relPath)
	if err != nil {
		return "", err
	}
	for _, sk := range s.skills {
		if sk.Name != name {
			continue
		}
		if cleanRel == "SKILL.md" {
			return sk.Content, nil
		}
		if content, ok := sk.Resources[cleanRel]; ok {
			return content, nil
		}
		return "", fmt.Errorf("resource %q not found in skill %q", cleanRel, name)
	}
	return "", fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
}

func (s *StaticSource) ListSkillResources(_ context.Context, name string) ([]string, error) {
	for _, sk := range s.skills {
		if sk.Name != name {
			continue
		}
		out := make([]string, 0, len(sk.Resources))
		for k := range sk.Resources {
			if k != "SKILL.md" {
				out = append(out, k)
			}
		}
		sort.Strings(out)
		if len(out) > maxListedResources {
			out = out[:maxListedResources]
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: %q", runtime.ErrSkillNotFound, name)
}

// normalizeSkillRelPath validates and normalizes a skill-relative resource path.
// Empty paths default to "SKILL.md". Absolute paths and traversal ("..") are rejected.
func normalizeSkillRelPath(relPath string) (string, error) {
	rel := strings.TrimSpace(relPath)
	if rel == "" {
		return "SKILL.md", nil
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") {
		return "", fmt.Errorf("skill resource path %q must be relative", relPath)
	}
	clean := path.Clean(strings.ReplaceAll(rel, "\\", "/"))
	if clean == "." || clean == "" {
		return "SKILL.md", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("skill resource path %q escapes skill directory", relPath)
	}
	return clean, nil
}

func readLocalSkillFile(skillMDPath, relPath string) (string, error) {
	cleanRel, err := normalizeSkillRelPath(relPath)
	if err != nil {
		return "", err
	}
	realBase, err := resolveSkillBaseDir(skillMDPath)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(realBase, filepath.FromSlash(cleanRel))
	realTarget, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", err
	}
	relCheck, err := filepath.Rel(realBase, realTarget)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("skill resource path %q escapes skill directory", relPath)
	}
	data, err := readBoundedFile(realTarget, MaxSkillFileBytes)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func listLocalSkillResources(skillMDPath string) ([]string, error) {
	realBase, err := resolveSkillBaseDir(skillMDPath)
	if err != nil {
		return nil, err
	}
	var out []string
	_ = filepath.WalkDir(realBase, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != realBase && (d.Name() == ".git" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(realBase, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "" || rel == "SKILL.md" {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			realTarget, serr := filepath.EvalSymlinks(p)
			if serr != nil {
				return nil
			}
			chk, cerr := filepath.Rel(realBase, realTarget)
			if cerr != nil || chk == ".." || strings.HasPrefix(chk, ".."+string(filepath.Separator)) {
				return nil
			}
		}
		out = append(out, rel)
		if len(out) >= maxListedResources {
			return fs.SkipAll
		}
		return nil
	})
	sort.Strings(out)
	return out, nil
}

func resolveSkillBaseDir(skillMDPath string) (string, error) {
	baseDir := filepath.Dir(skillMDPath)
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err == nil {
		return realBase, nil
	}
	return filepath.Abs(baseDir)
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, path, maxBytes)
}

func readBoundedFSFile(fsys fs.FS, name string, maxBytes int64) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, name, maxBytes)
}

func readBounded(r io.Reader, label string, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("skill file %q exceeds maximum size of %d bytes", label, maxBytes)
	}
	return data, nil
}

var (
	_ runtime.SkillSource         = (*DirSource)(nil)
	_ runtime.SkillReader         = (*DirSource)(nil)
	_ runtime.SkillResourceLister = (*DirSource)(nil)
	_ runtime.SkillSource         = (*FSSource)(nil)
	_ runtime.SkillReader         = (*FSSource)(nil)
	_ runtime.SkillResourceLister = (*FSSource)(nil)
	_ runtime.SkillSource         = (*StaticSource)(nil)
	_ runtime.SkillReader         = (*StaticSource)(nil)
	_ runtime.SkillResourceLister = (*StaticSource)(nil)
)
