package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/skoowoo/axle/runtime"
	"gopkg.in/yaml.v3"
)

const (
	MaxNameLength          = 64
	MaxDescriptionLength   = 1024
	MaxCompatibilityLength = 500
)

// ValidationIssue describes one Agent Skills specification violation.
type ValidationIssue struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (v ValidationIssue) String() string {
	return fmt.Sprintf("%s: %s", v.Field, v.Message)
}

// ValidationResult holds the validation outcome for one SKILL.md file.
type ValidationResult struct {
	Name   string            `json:"name"`
	Path   string            `json:"path,omitempty"`
	Valid  bool              `json:"valid"`
	Issues []ValidationIssue `json:"issues,omitempty"`
}

// ValidateFile reads and validates a single SKILL.md file against the Agent Skills spec,
// catching missing/invalid YAML frontmatter as well as field-level violations.
func ValidateFile(filePath string) ValidationResult {
	parent := filepath.Base(filepath.Dir(filePath))
	res := ValidationResult{Name: parent, Path: filePath}

	data, err := readBoundedFile(filePath, MaxSkillFileBytes)
	if err != nil {
		res.Issues = []ValidationIssue{{Field: "file", Message: err.Error()}}
		return res
	}

	text := normalizeNewlines(string(data))
	fm, _, ok := splitFrontmatter(text)
	if !ok {
		res.Issues = []ValidationIssue{{Field: "frontmatter", Message: "missing YAML frontmatter delimited by --- lines"}}
		return res
	}

	var doc frontmatterDoc
	if err := yaml.Unmarshal([]byte(fm), &doc); err != nil {
		res.Issues = []ValidationIssue{{Field: "frontmatter", Message: fmt.Sprintf("invalid YAML: %v", err)}}
		return res
	}

	name := strings.TrimSpace(doc.Name)
	if name != "" {
		res.Name = name
	}
	meta := runtime.SkillMeta{
		Name:          name,
		Description:   strings.TrimSpace(doc.Description),
		Path:          filePath,
		Compatibility: strings.TrimSpace(doc.Compatibility),
		License:       strings.TrimSpace(doc.License),
	}
	res.Issues = Validate(meta)
	res.Valid = len(res.Issues) == 0
	return res
}

// Validate scans all SKILL.md files under DirSource.Dirs (including malformed ones
// that List skips) and validates each against the Agent Skills specification.
func (s *DirSource) Validate(_ context.Context) []ValidationResult {
	var results []ValidationResult
	seenFiles := map[string]struct{}{}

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
			key := filePath
			if realPath, err := filepath.EvalSymlinks(filePath); err == nil {
				key = realPath
			}
			if _, dup := seenFiles[key]; dup {
				return
			}
			seenFiles[key] = struct{}{}
			results = append(results, ValidateFile(filePath))
		})
	}
	return results
}

// Validate checks a SkillMeta against the Agent Skills open specification (agentskills.io).
func Validate(meta runtime.SkillMeta) []ValidationIssue {
	var issues []ValidationIssue

	name := strings.TrimSpace(meta.Name)
	switch {
	case name == "":
		issues = append(issues, ValidationIssue{Field: "name", Message: "is required"})
	case utf8.RuneCountInString(name) > MaxNameLength:
		issues = append(issues, ValidationIssue{Field: "name", Message: fmt.Sprintf("exceeds %d characters", MaxNameLength)})
	default:
		if !isValidSkillName(name) {
			issues = append(issues, ValidationIssue{
				Field:   "name",
				Message: "must use only lowercase ASCII letters, digits, and single hyphens, without leading or trailing hyphens",
			})
		}
		if p := strings.TrimSpace(meta.Path); p != "" {
			parent := filepath.Base(filepath.Dir(p))
			if parent != "" && parent != "." && parent != string(filepath.Separator) && parent != name {
				issues = append(issues, ValidationIssue{
					Field:   "name",
					Message: fmt.Sprintf("must match parent directory name %q (got %q)", parent, name),
				})
			}
		}
	}

	desc := strings.TrimSpace(meta.Description)
	switch {
	case desc == "":
		issues = append(issues, ValidationIssue{Field: "description", Message: "is required"})
	case utf8.RuneCountInString(desc) > MaxDescriptionLength:
		issues = append(issues, ValidationIssue{Field: "description", Message: fmt.Sprintf("exceeds %d characters", MaxDescriptionLength)})
	}

	compat := strings.TrimSpace(meta.Compatibility)
	if utf8.RuneCountInString(compat) > MaxCompatibilityLength {
		issues = append(issues, ValidationIssue{Field: "compatibility", Message: fmt.Sprintf("exceeds %d characters", MaxCompatibilityLength)})
	}

	return issues
}

func isValidSkillName(name string) bool {
	if name == "" || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	prevHyphen := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if c == '-' {
			if prevHyphen {
				return false
			}
			prevHyphen = true
			continue
		}
		if !isLower && !isDigit {
			return false
		}
		prevHyphen = false
	}
	return true
}
