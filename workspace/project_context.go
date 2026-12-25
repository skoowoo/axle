package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// DefaultProjectContext reads AGENTS.md or CLAUDE.md from cwd when present.
func DefaultProjectContext(_ context.Context, cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		data, err := os.ReadFile(filepath.Join(cwd, name))
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			continue
		}
		return "<project_context file=\"" + name + "\">\n" + text + "\n</project_context>"
	}
	return ""
}

// ProjectContextSource returns a runtime.ProjectContextSource backed by DefaultProjectContext.
func ProjectContextSource() runtime.ProjectContextSource {
	return runtime.ProjectContextFunc(DefaultProjectContext)
}
