package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/runtime"
)

// RenderMarkdown performs lightweight, zero-dependency terminal Markdown formatting.
func RenderMarkdown(md string, th Theme, width int) string {
	lines := strings.Split(strings.TrimRight(md, "\n"), "\n")
	var out []string
	inCode := false
	var codeLang string
	var codeLines []string

	flushCode := func() {
		header := ""
		if codeLang != "" {
			header = th.Muted.Render(codeLang) + "\n"
		}
		boxW := max(width-4, 32)
		out = append(out, th.CodeBlock.MaxWidth(boxW).Render(header+strings.Join(codeLines, "\n")))
		codeLines = nil
		codeLang = ""
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if !inCode {
				inCode = true
				codeLang = strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
			} else {
				inCode = false
				flushCode()
			}
			continue
		}
		if inCode {
			codeLines = append(codeLines, line)
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "### "):
			out = append(out, th.Heading.Render(strings.TrimPrefix(trimmed, "### ")))
		case strings.HasPrefix(trimmed, "## "):
			out = append(out, th.Heading.Render(strings.TrimPrefix(trimmed, "## ")))
		case strings.HasPrefix(trimmed, "# "):
			out = append(out, th.Heading.Render(strings.TrimPrefix(trimmed, "# ")))
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* "):
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			out = append(out, indent+th.Accent.Render("•")+" "+formatInline(trimmed[2:], th))
		default:
			out = append(out, formatInline(line, th))
		}
	}
	if inCode && len(codeLines) > 0 {
		flushCode()
	}
	return strings.Join(out, "\n")
}

func formatInline(s string, th Theme) string {
	var sb strings.Builder
	for len(s) > 0 {
		switch {
		case strings.HasPrefix(s, "`"):
			if end := strings.Index(s[1:], "`"); end > 0 {
				sb.WriteString(th.CodeInline.Render(s[1 : 1+end]))
				s = s[end+2:]
				continue
			}
		case strings.HasPrefix(s, "**"):
			if end := strings.Index(s[2:], "**"); end > 0 {
				sb.WriteString(th.Bold.Render(s[2 : 2+end]))
				s = s[end+4:]
				continue
			}
		}
		sb.WriteByte(s[0])
		s = s[1:]
	}
	return sb.String()
}

// formatToolSummary extracts a clean, human-readable summary from a tool call's JSON arguments.
func formatToolSummary(name string, rawInput json.RawMessage, cwd string) string {
	var m map[string]any
	if len(rawInput) == 0 || json.Unmarshal(rawInput, &m) != nil || len(m) == 0 {
		return ""
	}
	str := func(k string) string {
		if v, ok := m[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	num := func(k string) int {
		if v, ok := m[k].(float64); ok {
			return int(v)
		}
		return 0
	}
	relPath := func(p string) string {
		if p == "" {
			return ""
		}
		if cwd != "" && filepath.IsAbs(p) {
			if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}
		return shortenHome(p)
	}

	switch name {
	case "bash":
		return str("command")
	case "read":
		p := relPath(str("path"))
		off, lim := num("offset"), num("limit")
		if off > 0 && lim > 0 {
			return fmt.Sprintf("%s:%d-%d", p, off, off+lim-1)
		}
		if off > 0 {
			return fmt.Sprintf("%s:%d+", p, off)
		}
		return p
	case "edit", "write":
		return relPath(str("path"))
	case "glob":
		pat, p := str("pattern"), relPath(str("path"))
		switch {
		case pat != "" && p != "" && p != ".":
			return fmt.Sprintf("%s in %s", pat, p)
		case pat != "":
			return pat
		case p != "":
			return p
		default:
			return "*"
		}
	case "grep":
		pat, p := str("pattern"), relPath(str("path"))
		if p != "" && p != "." {
			return fmt.Sprintf("%q in %s", pat, p)
		}
		return fmt.Sprintf("%q", pat)
	default:
		return strings.TrimSpace(string(rawInput))
	}
}

func shortenHome(p string) string {
	if p == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return filepath.Clean(p)
}

func truncateDisplay(s string, maxCells int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if maxCells <= 4 {
		return s
	}
	return ansi.Truncate(s, maxCells, "…")
}

func lastLinePreview(s string, maxCells int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return truncateDisplay(l, maxCells)
		}
	}
	return ""
}

func formatRunUsage(res *runtime.RunResult) string {
	if res == nil {
		return ""
	}
	usage := fmt.Sprintf("in %d", res.TotalUsage.InputTokens)
	if res.TotalUsage.CacheReadTokens > 0 {
		usage += fmt.Sprintf(" (cache %d)", res.TotalUsage.CacheReadTokens)
	}
	return fmt.Sprintf("%s · out %d · %d step(s) · %.1fs",
		usage, res.TotalUsage.OutputTokens, res.Steps, res.Duration.Seconds())
}

func formatTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	default:
		return fmt.Sprintf("%d", n)
	}
}
