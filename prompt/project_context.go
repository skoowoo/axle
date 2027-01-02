package prompt

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxProjectContextBytes = 64 * 1024

// ProjectContextSource loads static project-level guidance (such as AGENTS.md)
// for inclusion in StaticPrefix.
type ProjectContextSource interface {
	Load(ctx context.Context, cwd string) string
}

// ProjectContextFunc adapts a function to ProjectContextSource.
type ProjectContextFunc func(ctx context.Context, cwd string) string

func (f ProjectContextFunc) Load(ctx context.Context, cwd string) string { return f(ctx, cwd) }

// DefaultProjectContextSource returns a ProjectContextSource that reads AGENTS.md
// from cwd when present.
func DefaultProjectContextSource() ProjectContextSource {
	return ProjectContextFunc(defaultProjectContext)
}

// NoProjectContext returns a ProjectContextSource that loads nothing.
func NoProjectContext() ProjectContextSource {
	return ProjectContextFunc(func(context.Context, string) string { return "" })
}

func defaultProjectContext(_ context.Context, cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(cwd, "AGENTS.md"))
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxProjectContextBytes))
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return ""
	}
	return "<project_context file=\"AGENTS.md\">\n" + text + "\n</project_context>"
}
