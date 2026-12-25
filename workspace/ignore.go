package workspace

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type ignoreRule struct {
	negate  bool
	dirOnly bool
	re      *regexp.Regexp
}

type ignoreLayer struct {
	dir   string
	rules []ignoreRule
}

type ignorer struct {
	layers []ignoreLayer
}

func (g *ignorer) pushDir(dir string) {
	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		return
	}
	rules := parseIgnore(string(data))
	if len(rules) == 0 {
		return
	}
	g.layers = append(g.layers, ignoreLayer{dir: dir, rules: rules})
}

func (g *ignorer) sync(path string) {
	for len(g.layers) > 0 {
		dir := g.layers[len(g.layers)-1].dir
		if path == dir || strings.HasPrefix(path, dir+string(filepath.Separator)) {
			return
		}
		g.layers = g.layers[:len(g.layers)-1]
	}
}

func (g *ignorer) ignored(abs string, isDir bool) bool {
	ignored := false
	for _, layer := range g.layers {
		rel, err := filepath.Rel(layer.dir, abs)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		rel = filepath.ToSlash(rel)
		for _, rule := range layer.rules {
			if rule.dirOnly && !isDir {
				continue
			}
			if rule.re.MatchString(rel) {
				ignored = !rule.negate
			}
		}
	}
	return ignored
}

func parseIgnore(text string) []ignoreRule {
	var rules []ignoreRule
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := ignoreRule{}
		if strings.HasPrefix(line, "!") {
			rule.negate = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if line == "" {
			continue
		}
		anchored := strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		re, err := regexp.Compile(globToIgnore(line, anchored))
		if err != nil {
			continue
		}
		rule.re = re
		rules = append(rules, rule)
	}
	return rules
}

func globToIgnore(pattern string, anchored bool) string {
	var b strings.Builder
	if anchored {
		b.WriteByte('^')
	} else {
		b.WriteString(`(?:^|.*/)`)
	}
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				b.WriteString(`.*`)
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
				}
			} else {
				b.WriteString(`[^/]*`)
			}
		case '?':
			b.WriteString(`[^/]`)
		default:
			if strings.ContainsRune(`.+()|[]{}^$\\`, rune(pattern[i])) {
				b.WriteByte('\\')
			}
			b.WriteByte(pattern[i])
		}
	}
	b.WriteByte('$')
	return b.String()
}
