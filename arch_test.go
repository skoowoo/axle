package axle_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const rootModule = "github.com/skoowoo/axle"

// TestArchitecturalBoundaries enforces the package dependency DAG documented in AGENTS.md
// recursively across non-test Go sources so layer inversions cannot silently re-enter.
func TestArchitecturalBoundaries(t *testing.T) {
	rules := []struct {
		dir       string
		recursive bool
		forbidden []string
	}{
		{
			dir:       "runtime",
			recursive: true,
			forbidden: []string{
				"os",
				"os/exec",
				"path/filepath",
				"github.com/google/jsonschema-go",
				rootModule,
				rootModule + "/",
			},
		},
		{
			dir:       "policy",
			recursive: true,
			forbidden: []string{
				"os",
				"os/exec",
				"path/filepath",
				"github.com/google/jsonschema-go",
				rootModule,
				rootModule + "/llmprovider",
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/session",
				rootModule + "/session/",
				rootModule + "/prompt",
				rootModule + "/tool",
				rootModule + "/tool/",
				rootModule + "/skill",
				rootModule + "/mcpclient",
				rootModule + "/observe",
				rootModule + "/agsh",
			},
		},
		{
			dir:       "session/compact",
			recursive: true,
			forbidden: []string{
				"os",
				"os/exec",
				"path/filepath",
				rootModule,
				rootModule + "/session/store",
				rootModule + "/policy",
				rootModule + "/tool",
				rootModule + "/tool/",
				rootModule + "/skill",
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/prompt",
				rootModule + "/mcpclient",
				rootModule + "/observe",
			},
		},
		{
			dir:       "session/store",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/session/compact",
				rootModule + "/policy",
				rootModule + "/tool",
				rootModule + "/tool/",
				rootModule + "/skill",
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/prompt",
				rootModule + "/mcpclient",
				rootModule + "/observe",
			},
		},
		{
			dir:       "tool/dispatch",
			recursive: true,
			forbidden: []string{
				"os",
				"os/exec",
				"path/filepath",
				"github.com/google/jsonschema-go",
				rootModule,
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/policy",
				rootModule + "/session",
				rootModule + "/session/",
				rootModule + "/prompt",
				rootModule + "/skill",
				rootModule + "/mcpclient",
				rootModule + "/observe",
				rootModule + "/tool",
				rootModule + "/tool/builtin",
			},
		},
		{
			dir:       "llmprovider",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/policy",
				rootModule + "/session",
				rootModule + "/session/",
				rootModule + "/prompt",
				rootModule + "/tool",
				rootModule + "/tool/",
				rootModule + "/skill",
				rootModule + "/mcpclient",
				rootModule + "/observe",
				rootModule + "/agsh",
			},
		},
		{
			dir:       "workspace",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/permission",
				rootModule + "/prompt",
				rootModule + "/session",
				rootModule + "/tool",
				rootModule + "/skill",
				rootModule + "/mcpclient",
				rootModule + "/observe",
			},
		},
		{
			dir:       "permission",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/workspace",
				rootModule + "/tool",
				rootModule + "/skill",
				rootModule + "/session",
				rootModule + "/prompt",
				rootModule + "/mcpclient",
				rootModule + "/observe",
			},
		},
		{
			dir:       "session",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/policy",
				rootModule + "/prompt",
				rootModule + "/skill",
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/mcpclient",
				rootModule + "/observe",
				rootModule + "/tool",
				rootModule + "/tool/",
			},
		},
		{
			dir:       "tool",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/policy",
				rootModule + "/permission",
				rootModule + "/session",
				rootModule + "/session/",
				rootModule + "/prompt",
				rootModule + "/skill",
				rootModule + "/mcpclient",
				rootModule + "/observe",
			},
		},
		{
			dir:       "skill",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/session",
				rootModule + "/prompt",
				rootModule + "/mcpclient",
				rootModule + "/observe",
			},
		},
		{
			dir:       "mcpclient",
			recursive: true,
			forbidden: []string{
				rootModule, // exact root package (no mcpclient -> axle inversion)
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/session",
				rootModule + "/prompt",
				rootModule + "/tool",
				rootModule + "/skill",
				rootModule + "/observe",
			},
		},
		{
			dir:       "observe",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/prompt",
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/session",
				rootModule + "/tool",
				rootModule + "/skill",
				rootModule + "/mcpclient",
			},
		},
		{
			dir:       "prompt",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/workspace",
				rootModule + "/permission",
				rootModule + "/policy",
				rootModule + "/session",
				rootModule + "/session/",
				rootModule + "/tool",
				rootModule + "/tool/",
				rootModule + "/mcpclient",
				rootModule + "/observe",
			},
		},
		{
			dir:       "agsh",
			recursive: true,
			forbidden: []string{
				rootModule,
				rootModule + "/permission",
				rootModule + "/runtime",
				rootModule + "/workspace",
				rootModule + "/session",
				rootModule + "/tool",
			},
		},
		{
			dir:       ".",
			recursive: false,
			forbidden: []string{
				rootModule + "/cmd/",
				"github.com/spf13/cobra",
				"charm.land/",
				"github.com/pelletier/go-toml",
			},
		},
	}

	fset := token.NewFileSet()
	for _, rule := range rules {
		err := filepath.WalkDir(rule.dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != rule.dir && !rule.recursive {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			for _, imp := range f.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				for _, bad := range rule.forbidden {
					if matchesForbidden(impPath, bad) {
						t.Errorf("architectural boundary violation: %s imports %q (forbidden by rule %q)", path, impPath, bad)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk dir %q: %v", rule.dir, err)
		}
	}
}

func matchesForbidden(impPath, rule string) bool {
	if strings.HasSuffix(rule, "/") {
		return strings.HasPrefix(impPath, rule)
	}
	return impPath == rule
}
