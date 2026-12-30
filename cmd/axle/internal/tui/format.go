package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/permission"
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
	case "subagent":
		return str("task")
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

// humanToolActivity maps an internal tool call into calm, plain-language active and
// completed labels suitable for non-coding workbench users.
func humanToolActivity(name, summary string) (active, done string) {
	shortSum := strings.TrimSpace(summary)
	switch name {
	case "read":
		if shortSum != "" {
			return "Reading " + shortSum, "Read " + shortSum
		}
		return "Reading file", "Read file"
	case "edit":
		if shortSum != "" {
			return "Updating " + shortSum, "Updated " + shortSum
		}
		return "Updating file", "Updated file"
	case "write":
		if shortSum != "" {
			return "Writing " + shortSum, "Saved " + shortSum
		}
		return "Writing file", "Saved file"
	case "load_skill":
		if shortSum != "" {
			return "Loading skill " + shortSum, "Loaded skill " + shortSum
		}
		return "Loading skill", "Loaded skill"
	case "recall_history":
		return "Searching earlier notes", "Checked earlier notes"
	case "subagent":
		if shortSum != "" {
			return "Working on subtask: " + shortSum, "Finished subtask: " + shortSum
		}
		return "Working on subtask", "Finished subtask"
	case "bash":
		return humanBashActivity(shortSum)
	default:
		if server, toolName, ok := strings.Cut(name, "__"); ok && server != "" && toolName != "" {
			label := server + ": " + toolName
			return "Using " + label, "Used " + label
		}
		if shortSum != "" {
			return "Running " + name + " " + shortSum, "Finished " + name + " " + shortSum
		}
		return "Running " + name, "Finished " + name
	}
}

func humanBashActivity(cmd string) (active, done string) {
	lead := leadingBashCommand(cmd)
	switch lead {
	case "ls", "find", "fd", "tree", "du", "stat", "file", "wc":
		return "Scanning files", "Scanned files"
	case "rg", "grep", "egrep", "fgrep", "ag", "ack":
		return "Searching files", "Searched files"
	case "cat", "head", "tail", "sed", "less":
		return "Reading file content", "Read file content"
	case "jq", "awk", "python", "python3", "node", "sort", "uniq", "cut", "tr", "sqlite3", "duckdb":
		return "Processing data", "Processed data"
	case "curl", "wget", "http":
		return "Fetching remote data", "Fetched remote data"
	case "mv":
		return "Moving or renaming files", "Moved or renamed files"
	case "cp", "rsync":
		return "Copying files", "Copied files"
	case "mkdir":
		return "Creating folder", "Created folder"
	case "rm", "rmdir", "unlink":
		return "Removing files", "Removed files"
	case "zip", "unzip", "tar", "gzip", "gunzip":
		return "Working with archive", "Processed archive"
	default:
		compact := CompactBashLabel(cmd)
		if compact != "" {
			return "Running " + compact, "Ran " + compact
		}
		return "Running command", "Ran command"
	}
}

// humanApprovalHeadline describes the real-world intent of a pending tool approval
// in plain language while the exact command or file path is shown directly underneath.
func humanApprovalHeadline(name, summary string) string {
	switch name {
	case "write":
		return "Create or overwrite file?"
	case "edit":
		return "Modify file?"
	case "bash":
		switch leadingBashCommand(summary) {
		case "rm", "rmdir", "unlink":
			return "Delete files?"
		case "mv":
			return "Move or rename files?"
		case "cp", "rsync":
			return "Copy files?"
		case "mkdir":
			return "Create folder?"
		case "curl", "wget", "http":
			return "Access external network?"
		case "chmod", "chown":
			return "Change file permissions?"
		default:
			return "Run shell command?"
		}
	default:
		if server, toolName, ok := strings.Cut(name, "__"); ok && server != "" && toolName != "" {
			return fmt.Sprintf("Run %s tool (%s)?", server, toolName)
		}
		return "Allow " + name + "?"
	}
}

func leadingBashCommand(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	fields := strings.Fields(cmd)
	for _, f := range fields {
		// Skip leading VAR=val env assignments.
		if strings.Contains(f, "=") && !strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "/") {
			continue
		}
		base := filepath.Base(strings.Trim(f, `"'`))
		return strings.ToLower(base)
	}
	return ""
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

func permissionModeDisplay(modeStr string) (label, shortDesc string, mode permission.Mode) {
	parsed, ok := permission.ParseMode(modeStr)
	if !ok {
		parsed = permission.ModeStandard
	}
	switch parsed {
	case permission.ModeReadOnly:
		return "Read-only", "analyze only, no file edits", parsed
	case permission.ModeSupervised:
		return "Supervised", "confirm every change", parsed
	case permission.ModePermissive:
		return "Permissive", "autonomous in workspace", parsed
	default:
		return "Standard", "safe edits, ask on risky actions", permission.ModeStandard
	}
}

func renderPermissionModeBadge(modeStr string, th Theme) string {
	label, _, parsed := permissionModeDisplay(modeStr)
	switch parsed {
	case permission.ModeReadOnly:
		return th.PermissionReadOnly.Render(label)
	case permission.ModeSupervised:
		return th.PermissionSupervised.Render(label)
	case permission.ModePermissive:
		return th.PermissionPermissive.Render(label)
	default:
		return th.PermissionStandard.Render(label)
	}
}

func shortModelLabel(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if _, bare, ok := strings.Cut(id, "/"); ok && bare != "" {
		return bare
	}
	return id
}
