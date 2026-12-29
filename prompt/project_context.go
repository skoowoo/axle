package prompt

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// DefaultProjectContext reads AGENTS.md from cwd when present.
func DefaultProjectContext(_ context.Context, cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(cwd, "AGENTS.md"))
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return ""
	}
	return "<project_context file=\"AGENTS.md\">\n" + text + "\n</project_context>"
}

// ProjectContextSource returns a runtime.ProjectContextSource backed by DefaultProjectContext.
func ProjectContextSource() runtime.ProjectContextSource {
	return runtime.ProjectContextFunc(DefaultProjectContext)
}

// NoProjectContext returns a ProjectContextSource that loads nothing.
func NoProjectContext() runtime.ProjectContextSource {
	return runtime.ProjectContextFunc(func(context.Context, string) string { return "" })
}
