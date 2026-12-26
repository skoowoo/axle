package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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
		maxLineW := 0
		if codeLang != "" {
			header = th.Muted.Render(codeLang) + "\n"
			maxLineW = ansi.StringWidth(codeLang)
		}
		for _, cl := range codeLines {
			if w := ansi.StringWidth(cl); w > maxLineW {
				maxLineW = w
			}
		}
		boxW := max(width-4, 32)
		targetW := min(max(maxLineW+4, 16), boxW)
		out = append(out, th.CodeBlock.Width(targetW).Render(header+strings.Join(codeLines, "\n")))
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

// FormatToolSummary extracts a clean, human-readable summary from a tool call's JSON arguments.
func FormatToolSummary(name string, rawInput json.RawMessage, cwd string) string {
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
		return ShortenHome(p)
	}

	switch name {
	case "bash":
		return stripRedundantCD(str("command"), cwd)
	case "ask_user":
		return str("question")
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
	case "load_skill":
		n, p := str("name"), str("path")
		if p != "" && p != "SKILL.md" {
			return fmt.Sprintf("%s · %s", n, p)
		}
		return n
	case "recall_history":
		if id := str("record_id"); id != "" {
			return "#" + id
		}
		if q := str("query"); q != "" {
			return fmt.Sprintf("%q", q)
		}
		return "timeline"
	case "mcp_read_resource":
		return fmt.Sprintf("%s %s", str("server"), str("uri"))
	case "mcp_get_prompt":
		return fmt.Sprintf("%s/%s", str("server"), str("name"))
	case "mcp_list_resources", "mcp_list_prompts":
		return ""
	default:
		if strings.Contains(name, "__") {
			return formatMCPCompactArgs(m)
		}
		return strings.TrimSpace(string(rawInput))
	}
}

func formatMCPCompactArgs(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, min(len(keys), 3))
	for i, k := range keys {
		if i >= 3 {
			parts = append(parts, fmt.Sprintf("+%d", len(keys)-3))
			break
		}
		var val string
		switch v := m[k].(type) {
		case string:
			val = fmt.Sprintf("%q", truncateDisplay(v, 28))
		default:
			b, _ := json.Marshal(v)
			val = truncateDisplay(string(b), 28)
		}
		parts = append(parts, k+"="+val)
	}
	return strings.Join(parts, " ")
}

// stripRedundantCD removes leading `cd <cwd> && ` or `cd "<cwd>" && ` prefixes
// so bash summaries lead immediately with the meaningful command.
func stripRedundantCD(cmd, cwd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || cwd == "" || !strings.HasPrefix(cmd, "cd ") {
		return cmd
	}
	cleanCwd := filepath.Clean(cwd)
	shortCwd := ShortenHome(cleanCwd)
	candidates := []string{
		cleanCwd,
		`"` + cleanCwd + `"`,
		`'` + cleanCwd + `'`,
	}
	if shortCwd != cleanCwd {
		candidates = append(candidates, shortCwd, `"`+shortCwd+`"`, `'`+shortCwd+`'`)
	}
	rest := strings.TrimSpace(strings.TrimPrefix(cmd, "cd "))
	for _, c := range candidates {
		if !strings.HasPrefix(rest, c) {
			continue
		}
		after := strings.TrimSpace(rest[len(c):])
		if strings.HasPrefix(after, "&&") {
			if stripped := strings.TrimSpace(after[2:]); stripped != "" {
				return stripped
			}
		} else if strings.HasPrefix(after, ";") {
			if stripped := strings.TrimSpace(after[1:]); stripped != "" {
				return stripped
			}
		}
	}
	return cmd
}

// wrapLines wraps text into visual lines of at most width cells, capping at maxLines.
func wrapLines(text string, width, maxLines int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if width <= 8 {
		width = 8
	}
	rawLines := strings.Split(text, "\n")
	var out []string
	for _, rl := range rawLines {
		rl = strings.TrimRight(rl, "\r")
		if rl == "" {
			out = append(out, "")
			continue
		}
		runes := []rune(rl)
		for len(runes) > 0 {
			cells := 0
			cut := 0
			for cut < len(runes) {
				rw := ansi.StringWidth(string(runes[cut]))
				if rw <= 0 {
					rw = 1
				}
				if cells+rw > width && cut > 0 {
					break
				}
				cells += rw
				cut++
			}
			out = append(out, string(runes[:cut]))
			runes = runes[cut:]
		}
	}
	if maxLines > 0 && len(out) > maxLines {
		extra := len(out) - (maxLines - 1)
		out = append(out[:maxLines-1], fmt.Sprintf("… (+%d more lines)", extra))
	}
	return out
}

// CompactBashLabel extracts the leading meaningful command from a chained shell
// snippet for compact "explored N items: ..." summaries.
func CompactBashLabel(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	for _, sep := range []string{"&&", ";", "|"} {
		if idx := strings.Index(cmd, sep); idx > 0 {
			cmd = strings.TrimSpace(cmd[:idx])
		}
	}
	out := truncateDisplay(cmd, 24)
	// Clean dangling escape or unclosed quote fragments left by mid-argument truncation.
	out = strings.TrimRight(out, `\`)
	if strings.Count(out, `"`)%2 == 1 {
		out = strings.ReplaceAll(out, `"`, "")
	}
	if strings.Count(out, `'`)%2 == 1 {
		out = strings.ReplaceAll(out, `'`, "")
	}
	return strings.TrimSpace(out)
}

// ShortenHome replaces a leading user home directory prefix with "~".
func ShortenHome(p string) string {
	if p == "" {
		return ""
	}
	clean := filepath.Clean(p)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		if clean == cleanHome {
			return "~"
		}
		if strings.HasPrefix(clean, cleanHome+string(filepath.Separator)) {
			return "~" + strings.TrimPrefix(clean, cleanHome)
		}
	}
	return clean
}

func renderUserBar(text string, th Theme, width int) string {
	if width > 0 {
		return th.UserBar.Width(max(width-2, 24)).Render(text)
	}
	return th.UserBar.Render(text)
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
