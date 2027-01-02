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

// contentWidth is the widest line the fullscreen frame may emit.
// The last column stays empty so a full line does not autowrap.
func contentWidth(terminal int) int {
	if terminal <= 1 {
		return max(terminal, 0)
	}
	return terminal - 1
}

// boxWidth is the rendered width of bordered chrome. It never exceeds contentWidth.
func boxWidth(terminal int) int {
	return max(contentWidth(terminal), 1)
}

// cappedBoxWidth keeps a visual maximum without letting chrome grow past the terminal.
func cappedBoxWidth(terminal, cap int) int {
	w := boxWidth(terminal)
	if cap > 0 && w > cap {
		return cap
	}
	return w
}

// fitLiveView is the last width guard for the frame. Components should already
// emit lines within contentWidth; this only stops a missed line from wrapping.
func fitLiveView(s string, terminal int) string {
	limit := contentWidth(terminal)
	if s == "" || limit <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	changed := false
	for i, line := range lines {
		if ansi.StringWidth(line) > limit {
			lines[i] = ansi.Truncate(line, limit, "")
			changed = true
		}
	}
	if !changed {
		return s
	}
	return strings.Join(lines, "\n")
}

// fitFrame clamps a fullscreen frame to the terminal. Overflow keeps the
// bottom rows so the composer and status bar stay visible.
func fitFrame(s string, width, height int) string {
	s = fitLiveView(s, width)
	if height <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// RenderMarkdown formats Markdown and fits every block to contentWidth.
// Callers must not wrap the result again.
func RenderMarkdown(md string, th Theme, width int) string {
	limit := contentWidth(width)
	lines := strings.Split(strings.TrimRight(md, "\n"), "\n")
	var out []string
	inCode := false
	var codeLang string
	var codeLines []string

	flushCode := func() {
		header := ""
		inner := max(limit-4, 1)
		var wrapped []string
		if limit > 0 {
			for _, cl := range codeLines {
				wrapped = append(wrapped, wrapVisualLines(cl, inner)...)
			}
		} else {
			wrapped = append(wrapped, codeLines...)
		}
		maxLineW := 0
		if codeLang != "" {
			header = th.Muted.Render(codeLang) + "\n"
			maxLineW = ansi.StringWidth(codeLang)
		}
		for _, cl := range wrapped {
			if w := ansi.StringWidth(cl); w > maxLineW {
				maxLineW = w
			}
		}
		targetW := maxLineW + 4
		if limit > 0 {
			floor := min(16, limit)
			if targetW < floor {
				targetW = floor
			}
			if targetW > limit {
				targetW = limit
			}
		} else if targetW < 1 {
			targetW = 1
		}
		out = append(out, th.CodeBlock.Width(targetW).Render(header+strings.Join(wrapped, "\n")))
		codeLines = nil
		codeLang = ""
	}

	emit := func(block string) {
		if limit > 0 {
			out = append(out, wrapVisualLines(block, limit)...)
			return
		}
		out = append(out, block)
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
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
		if table, n := consumeMarkdownTable(lines[i:]); n > 0 {
			out = append(out, renderMarkdownTable(table, th, limit)...)
			i += n - 1
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "### "):
			emit(th.Heading.Render(strings.TrimPrefix(trimmed, "### ")))
		case strings.HasPrefix(trimmed, "## "):
			emit(th.Heading.Render(strings.TrimPrefix(trimmed, "## ")))
		case strings.HasPrefix(trimmed, "# "):
			emit(th.Heading.Render(strings.TrimPrefix(trimmed, "# ")))
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* "):
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			prefix := indent + th.Accent.Render("•") + " "
			out = append(out, wrapHanging(prefix, formatInline(trimmed[2:], th), limit)...)
		default:
			emit(formatInline(line, th))
		}
	}
	if inCode && len(codeLines) > 0 {
		flushCode()
	}
	return strings.Join(out, "\n")
}

type tableAlign int

const (
	alignLeft tableAlign = iota
	alignCenter
	alignRight
)

type markdownTable struct {
	rows   [][]string
	aligns []tableAlign
}

func consumeMarkdownTable(lines []string) (markdownTable, int) {
	if len(lines) < 2 {
		return markdownTable{}, 0
	}
	header, ok := parseTableRow(lines[0])
	if !ok || len(header) < 2 || !isTableSeparator(lines[1]) {
		return markdownTable{}, 0
	}
	sep, _ := parseTableRow(lines[1])
	if len(sep) != len(header) {
		return markdownTable{}, 0
	}
	table := markdownTable{
		rows:   [][]string{header},
		aligns: make([]tableAlign, len(header)),
	}
	for i, spec := range sep {
		table.aligns[i] = parseTableAlign(spec)
	}
	n := 2
	for n < len(lines) {
		if strings.TrimSpace(lines[n]) == "" {
			break
		}
		row, ok := parseTableRow(lines[n])
		if !ok {
			break
		}
		table.rows = append(table.rows, fitTableRow(row, len(header)))
		n++
	}
	return table, n
}

func parseTableRow(line string) ([]string, bool) {
	line = strings.TrimSpace(line)
	if !strings.Contains(line, "|") {
		return nil, false
	}
	if strings.HasPrefix(line, "|") {
		line = strings.TrimPrefix(line, "|")
	}
	if strings.HasSuffix(line, "|") && !strings.HasSuffix(line, `\|`) {
		line = strings.TrimSuffix(line, "|")
	}
	var cells []string
	var b strings.Builder
	for i := 0; i < len(line); i++ {
		if line[i] == '\\' && i+1 < len(line) && line[i+1] == '|' {
			b.WriteByte('|')
			i++
			continue
		}
		if line[i] == '|' {
			cells = append(cells, strings.TrimSpace(b.String()))
			b.Reset()
			continue
		}
		b.WriteByte(line[i])
	}
	cells = append(cells, strings.TrimSpace(b.String()))
	if len(cells) < 2 {
		return nil, false
	}
	return cells, true
}

func isTableSeparator(line string) bool {
	cells, ok := parseTableRow(line)
	if !ok {
		return false
	}
	for _, cell := range cells {
		cell = strings.TrimSpace(cell)
		if cell == "" {
			return false
		}
		core := strings.TrimPrefix(cell, ":")
		core = strings.TrimSuffix(core, ":")
		if core == "" || strings.Trim(core, "-") != "" || !strings.Contains(core, "-") {
			return false
		}
	}
	return true
}

func parseTableAlign(spec string) tableAlign {
	spec = strings.TrimSpace(spec)
	left := strings.HasPrefix(spec, ":")
	right := strings.HasSuffix(spec, ":")
	switch {
	case left && right:
		return alignCenter
	case right:
		return alignRight
	default:
		return alignLeft
	}
}

func fitTableRow(row []string, n int) []string {
	out := make([]string, n)
	copy(out, row)
	return out
}

func renderMarkdownTable(table markdownTable, th Theme, limit int) []string {
	if len(table.rows) == 0 || len(table.aligns) == 0 {
		return nil
	}
	n := len(table.aligns)
	chrome := 3*n + 1
	natural := make([]int, n)
	minW := make([]int, n)
	for i := range minW {
		minW[i] = 1
	}
	for _, row := range table.rows {
		for i := 0; i < n; i++ {
			cell := ""
			if i < len(row) {
				cell = row[i]
			}
			styled := formatInline(cell, th)
			if w := ansi.StringWidth(styled); w > natural[i] {
				natural[i] = w
			}
			if w := widestRuneWidth(styled); w > minW[i] {
				minW[i] = w
			}
		}
	}
	for i := range natural {
		if natural[i] < minW[i] {
			natural[i] = minW[i]
		}
	}

	minSum := 0
	for _, w := range minW {
		minSum += w
	}
	if limit <= 8 || chrome+minSum > limit {
		return renderStackedTable(table, th, limit)
	}

	widths := shrinkTableColumns(natural, minW, limit-chrome)
	sum := 0
	for _, w := range widths {
		sum += w
	}
	if chrome+sum > limit {
		return renderStackedTable(table, th, limit)
	}

	var out []string
	out = append(out, th.Muted.Render(tableRule(widths, "┌", "┬", "┐")))
	out = append(out, renderTableRow(table.rows[0], widths, table.aligns, th, true)...)
	if len(table.rows) > 1 {
		out = append(out, th.Muted.Render(tableRule(widths, "├", "┼", "┤")))
		for _, row := range table.rows[1:] {
			out = append(out, renderTableRow(row, widths, table.aligns, th, false)...)
		}
	}
	out = append(out, th.Muted.Render(tableRule(widths, "└", "┴", "┘")))
	return out
}

func renderStackedTable(table markdownTable, th Theme, limit int) []string {
	var out []string
	headers := table.rows[0]
	for r, row := range table.rows {
		if r == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		for i, header := range headers {
			label := th.Bold.Render(formatInline(header, th))
			value := ""
			if i < len(row) {
				value = formatInline(row[i], th)
			}
			out = append(out, wrapVisualLines(label, limit)...)
			if value != "" {
				out = append(out, wrapHanging("  ", value, limit)...)
			}
		}
	}
	if len(table.rows) == 1 {
		for _, header := range headers {
			out = append(out, wrapVisualLines(th.Bold.Render(formatInline(header, th)), limit)...)
		}
	}
	return out
}

func shrinkTableColumns(natural, minW []int, avail int) []int {
	widths := append([]int(nil), natural...)
	sum := 0
	for _, w := range widths {
		sum += w
	}
	if sum <= avail {
		return widths
	}
	for sum > avail {
		widest := -1
		for i, w := range widths {
			floor := 1
			if i < len(minW) && minW[i] > floor {
				floor = minW[i]
			}
			if w > floor && (widest < 0 || w > widths[widest]) {
				widest = i
			}
		}
		if widest < 0 {
			break
		}
		widths[widest]--
		sum--
	}
	return widths
}

func widestRuneWidth(s string) int {
	w := 1
	for _, r := range ansi.Strip(s) {
		if rw := ansi.StringWidth(string(r)); rw > w {
			w = rw
		}
	}
	return w
}

func renderTableRow(row []string, widths []int, aligns []tableAlign, th Theme, header bool) []string {
	wrapped := make([][]string, len(widths))
	height := 1
	for i := range widths {
		cell := ""
		if i < len(row) {
			cell = row[i]
		}
		styled := formatInline(cell, th)
		if header {
			styled = th.Bold.Render(styled)
		}
		parts := hardWrap(styled, widths[i])
		if len(parts) == 0 {
			parts = []string{""}
		}
		wrapped[i] = parts
		if len(parts) > height {
			height = len(parts)
		}
	}
	lines := make([]string, 0, height)
	for h := 0; h < height; h++ {
		var b strings.Builder
		b.WriteString(th.Muted.Render("│"))
		for i := range widths {
			part := ""
			if h < len(wrapped[i]) {
				part = wrapped[i][h]
			}
			b.WriteByte(' ')
			b.WriteString(padTableCell(part, widths[i], aligns[i]))
			b.WriteByte(' ')
			b.WriteString(th.Muted.Render("│"))
		}
		lines = append(lines, b.String())
	}
	return lines
}

func padTableCell(s string, width int, align tableAlign) string {
	w := ansi.StringWidth(s)
	if w > width {
		s = ansi.Truncate(s, width, "")
		w = ansi.StringWidth(s)
	}
	gap := width - w
	if gap < 0 {
		gap = 0
	}
	switch align {
	case alignRight:
		return strings.Repeat(" ", gap) + s
	case alignCenter:
		left := gap / 2
		return strings.Repeat(" ", left) + s + strings.Repeat(" ", gap-left)
	default:
		return s + strings.Repeat(" ", gap)
	}
}

func tableRule(widths []int, left, mid, right string) string {
	var b strings.Builder
	b.WriteString(left)
	for i, w := range widths {
		b.WriteString(strings.Repeat("─", w+2))
		if i == len(widths)-1 {
			b.WriteString(right)
		} else {
			b.WriteString(mid)
		}
	}
	return b.String()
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
	if width < 1 {
		width = 1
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
		out = append(out[:maxLines-1], ansi.Truncate(fmt.Sprintf("… (+%d more lines)", extra), width, "…"))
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
	w := contentWidth(width)
	if w <= 0 {
		return th.UserBar.Render(text)
	}
	return th.UserBar.Width(w).Render(text)
}

// fitPrintBlock fits non-Markdown transcript text to contentWidth.
// Markdown is rendered separately from its source.
func fitPrintBlock(s string, width int) string {
	w := contentWidth(width)
	if s == "" || w <= 0 {
		return s
	}
	return strings.Join(wrapVisualLines(s, w), "\n")
}

// wrapVisualLines fits each line to maxWidth. Continuation lines keep the
// leading spaces of the original line. Already-fitted lines, including code
// boxes, are left unchanged.
func wrapVisualLines(rendered string, maxWidth int) []string {
	raw := strings.Split(rendered, "\n")
	if maxWidth <= 0 {
		return raw
	}
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		out = append(out, wrapOneLine(line, maxWidth)...)
	}
	return out
}

func wrapOneLine(line string, maxWidth int) []string {
	if ansi.StringWidth(line) <= maxWidth {
		return []string{line}
	}
	leadW, lead := leadingSpaces(line)
	body := line[len(lead):]
	if leadW > 0 && leadW < maxWidth-1 && body != "" {
		parts := hardWrap(body, maxWidth-leadW)
		pad := strings.Repeat(" ", leadW)
		out := make([]string, 0, len(parts))
		for i, part := range parts {
			if i == 0 {
				out = append(out, lead+part)
				continue
			}
			out = append(out, pad+part)
		}
		return out
	}
	return hardWrap(line, maxWidth)
}

func wrapHanging(prefix, body string, width int) []string {
	if width <= 0 {
		if body == "" {
			return []string{prefix}
		}
		return []string{prefix + body}
	}
	prefixW := ansi.StringWidth(prefix)
	if body == "" || prefixW >= width-1 {
		return wrapOneLine(prefix+body, width)
	}
	parts := hardWrap(body, width-prefixW)
	if len(parts) == 0 {
		return []string{prefix}
	}
	pad := strings.Repeat(" ", prefixW)
	out := make([]string, 0, len(parts))
	out = append(out, prefix+parts[0])
	for _, part := range parts[1:] {
		out = append(out, pad+part)
	}
	return out
}

func hardWrap(line string, maxWidth int) []string {
	if line == "" || ansi.StringWidth(line) <= maxWidth {
		if line == "" {
			return []string{""}
		}
		return []string{line}
	}
	wrapped := ansi.Hardwrap(ansi.Wordwrap(line, maxWidth, "/"), maxWidth, true)
	return strings.Split(wrapped, "\n")
}

func leadingSpaces(s string) (int, string) {
	i := 0
	for i < len(s) && s[i] == ' ' {
		i++
	}
	return i, s[:i]
}

func truncateDisplay(s string, maxCells int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if maxCells <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= maxCells {
		return s
	}
	if maxCells == 1 {
		return ansi.Truncate(s, maxCells, "")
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
