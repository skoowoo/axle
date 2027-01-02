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

// TestArchitecturalBoundaries enforces Axle's unidirectional layered DAG:
//
//	Layer 0: runtime/   — pure Go stdlib only (no OS, no net, no external deps, no repo packages):
//	                      microkernel loop + narrow ports + shared ABI
//	Layer 1: subsystems — may import runtime/, NEVER axle root, NEVER sibling subsystems
//	                      (only workspace/permission -> agsh and tool/builtin -> workspace)
//	Layer 2: axle root  — assembles runtime/ + subsystems; never imports cmd/ or CLI/TUI/TOML
func TestArchitecturalBoundaries(t *testing.T) {
	allSubsystems := []string{
		rootModule,
		rootModule + "/llmprovider",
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
	}

	except := func(allow ...string) []string {
		allowSet := map[string]bool{}
		for _, a := range allow {
			allowSet[a] = true
		}
		var out []string
		for _, p := range allSubsystems {
			if !allowSet[p] {
				out = append(out, p)
			}
		}
		return out
	}

	rules := []struct {
		dir        string
		recursive  bool
		stdlibOnly bool
		forbidden  []string
	}{
		{
			dir:        "runtime",
			recursive:  true,
			stdlibOnly: true,
			forbidden: []string{
				"os",
				"os/exec",
				"path/filepath",
				"net",
				"net/http",
				"syscall",
				"io/fs",
				rootModule,
				rootModule + "/",
			},
		},
		{
			dir:       "policy",
			recursive: true,
			forbidden: append([]string{"os", "os/exec", "path/filepath", "github.com/google/jsonschema-go"}, except(rootModule+"/policy")...),
		},
		{
			dir:       "session/store",
			recursive: true,
			forbidden: except(rootModule + "/session/store"),
		},
		{
			dir:       "session",
			recursive: false,
			forbidden: append([]string{"os", "os/exec", "path/filepath"}, except(rootModule+"/session", rootModule+"/session/")...),
		},
		{
			dir:       "tool",
			recursive: false,
			forbidden: append([]string{"os", "os/exec", "path/filepath"}, except(rootModule+"/tool")...),
		},
		{
			dir:       "tool/builtin",
			recursive: true,
			forbidden: except(rootModule+"/tool/builtin", rootModule+"/workspace"),
		},
		{
			dir:       "llmprovider",
			recursive: true,
			forbidden: except(rootModule + "/llmprovider"),
		},
		{
			dir:       "workspace",
			recursive: true,
			forbidden: except(rootModule+"/workspace", rootModule+"/agsh"),
		},
		{
			dir:       "permission",
			recursive: true,
			forbidden: except(rootModule+"/permission", rootModule+"/agsh"),
		},
		{
			dir:       "skill",
			recursive: true,
			forbidden: except(rootModule + "/skill"),
		},
		{
			dir:       "mcpclient",
			recursive: true,
			forbidden: except(rootModule + "/mcpclient"),
		},
		{
			dir:       "observe",
			recursive: true,
			forbidden: except(rootModule + "/observe"),
		},
		{
			dir:       "prompt",
			recursive: true,
			forbidden: except(rootModule + "/prompt"),
		},
		{
			dir:       "agsh",
			recursive: true,
			forbidden: append([]string{rootModule + "/runtime"}, except(rootModule+"/agsh")...),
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
				if rule.stdlibOnly && isExternalImport(impPath) {
					t.Errorf("architectural boundary violation: %s imports external package %q (stdlib-only layer)", path, impPath)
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

func isExternalImport(impPath string) bool {
	first, _, _ := strings.Cut(impPath, "/")
	return strings.Contains(first, ".")
}

func matchesForbidden(impPath, rule string) bool {
	if strings.HasSuffix(rule, "/") {
		return strings.HasPrefix(impPath, rule)
	}
	return impPath == rule
}
