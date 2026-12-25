package skills

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"gopkg.in/yaml.v3"
)

type frontmatterDoc struct {
	Name          string         `yaml:"name"`
	Description   string         `yaml:"description"`
	Compatibility string         `yaml:"compatibility"`
	License       string         `yaml:"license"`
	AllowedTools  flexStringList `yaml:"allowed-tools"`
	AllowedTools2 flexStringList `yaml:"allowed_tools"`
	Metadata      map[string]any `yaml:"metadata"`
}

// flexStringList decodes either a YAML sequence ("- read") or a space/comma-separated scalar ("read bash").
type flexStringList []string

func (f *flexStringList) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.SequenceNode:
		var list []string
		if err := value.Decode(&list); err != nil {
			return err
		}
		for _, item := range list {
			if s := strings.TrimSpace(item); s != "" {
				*f = append(*f, s)
			}
		}
	case yaml.ScalarNode:
		for _, tok := range strings.Fields(strings.ReplaceAll(value.Value, ",", " ")) {
			if tok != "" {
				*f = append(*f, tok)
			}
		}
	}
	return nil
}

// StripFrontmatter removes a leading YAML frontmatter block (--- ... ---) from SKILL.md
// content and returns the trimmed Markdown body. If no valid frontmatter block is present,
// the normalized original content is returned unchanged.
func StripFrontmatter(content string) string {
	text := normalizeNewlines(content)
	_, body, ok := splitFrontmatter(text)
	if !ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(body)
}

// parseFrontmatter parses YAML frontmatter delimited by --- lines according to the Agent Skills spec.
// Per the spec, both name and description are required for a discoverable skill.
func parseFrontmatter(data []byte, fallbackPath string) (runtime.SkillMeta, bool) {
	text := normalizeNewlines(string(data))
	fm, _, ok := splitFrontmatter(text)
	if !ok {
		return runtime.SkillMeta{}, false
	}

	var doc frontmatterDoc
	if err := yaml.Unmarshal([]byte(fm), &doc); err != nil {
		return runtime.SkillMeta{}, false
	}

	name := strings.TrimSpace(doc.Name)
	if name == "" && fallbackPath != "" {
		dirName := filepath.Base(filepath.Dir(fallbackPath))
		if dirName != "" && dirName != "." && dirName != string(filepath.Separator) {
			name = dirName
		}
	}
	desc := strings.TrimSpace(doc.Description)
	if name == "" || desc == "" {
		return runtime.SkillMeta{}, false
	}

	allowed := append([]string(nil), doc.AllowedTools...)
	allowed = append(allowed, doc.AllowedTools2...)

	var meta map[string]string
	if len(doc.Metadata) > 0 {
		meta = make(map[string]string, len(doc.Metadata))
		for k, v := range doc.Metadata {
			if k = strings.TrimSpace(k); k != "" && v != nil {
				meta[k] = strings.TrimSpace(fmt.Sprint(v))
			}
		}
	}

	return runtime.SkillMeta{
		Name:          name,
		Description:   desc,
		Path:          fallbackPath,
		Compatibility: strings.TrimSpace(doc.Compatibility),
		AllowedTools:  allowed,
		License:       strings.TrimSpace(doc.License),
		Metadata:      meta,
	}, true
}

func normalizeNewlines(s string) string {
	s = strings.TrimPrefix(s, "\xef\xbb\xbf") // strip UTF-8 BOM
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func splitFrontmatter(text string) (frontmatter, body string, ok bool) {
	if !strings.HasPrefix(text, "---\n") {
		return "", "", false
	}
	rest := text[4:]
	endIdx, afterIdx := findClosingFence(rest)
	if endIdx < 0 {
		return "", "", false
	}
	return rest[:endIdx], rest[afterIdx:], true
}

func findClosingFence(s string) (start, after int) {
	offset := 0
	for {
		nl := strings.IndexByte(s[offset:], '\n')
		var line string
		var next int
		if nl < 0 {
			line = s[offset:]
			next = len(s)
		} else {
			line = s[offset : offset+nl]
			next = offset + nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			return offset, next
		}
		if nl < 0 {
			return -1, -1
		}
		offset = next
	}
}
