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

// parseFrontmatter parses YAML frontmatter delimited by --- lines according to the Agent Skills spec.
func parseFrontmatter(data []byte, fallbackPath string) (runtime.SkillMeta, bool) {
	text := strings.TrimPrefix(string(data), "\xef\xbb\xbf") // strip UTF-8 BOM
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	if !strings.HasPrefix(text, "---\n") && text != "---" {
		return runtime.SkillMeta{}, false
	}
	rest := text[4:]
	endIdx := findClosingFence(rest)
	if endIdx < 0 {
		return runtime.SkillMeta{}, false
	}

	var doc frontmatterDoc
	if err := yaml.Unmarshal([]byte(rest[:endIdx]), &doc); err != nil {
		return runtime.SkillMeta{}, false
	}

	name := strings.TrimSpace(doc.Name)
	if name == "" && fallbackPath != "" {
		name = filepath.Base(filepath.Dir(fallbackPath))
	}
	if name == "" {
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
		Name:         name,
		Description:  strings.TrimSpace(doc.Description),
		Path:         fallbackPath,
		AllowedTools: allowed,
		License:      strings.TrimSpace(doc.License),
		Metadata:     meta,
	}, true
}

func findClosingFence(s string) int {
	offset := 0
	for {
		nl := strings.IndexByte(s[offset:], '\n')
		var line string
		if nl < 0 {
			line = s[offset:]
		} else {
			line = s[offset : offset+nl]
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			return offset
		}
		if nl < 0 {
			return -1
		}
		offset += nl + 1
	}
}
