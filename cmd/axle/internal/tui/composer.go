package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type slashCmd struct {
	Name string
	Desc string
}

var slashCommands = []slashCmd{
	{"/model", "Switch AI model"},
	{"/reasoning", "Set reasoning effort (none/low/medium/high/max)"},
	{"/permission-mode", "Switch permission mode (readonly/supervised/standard/permissive)"},
	{"/permission-rules", "Inspect active permission rules"},
	{"/session-new", "Start a fresh session"},
	{"/session-resume", "Resume a previous session"},
	{"/session-fork", "Fork current session into a new branch"},
	{"/session-rename", "Rename current session"},
	{"/session-compact", "Compact current session context"},
	{"/skills", "Browse and use Agent Skills"},
	{"/mcp", "Inspect connected MCP servers & tools"},
	{"/context-inspect", "Inspect prompt context & cache stats"},
	{"/context-dump", "Dump full assembled prompt to file [path]"},
	{"/details", "Toggle technical details & token stats (Ctrl+O)"},
	{"/clear", "Clear screen"},
	{"/help", "Show available commands"},
	{"/exit", "Quit axle"},
}

func isKnownSlashCommand(cmd string) bool {
	for _, sc := range slashCommands {
		if sc.Name == cmd {
			return true
		}
	}
	return false
}

func isMidRunAllowedSlash(cmd string) bool {
	switch cmd {
	case "/help", "/permission-rules", "/context-inspect", "/context-dump", "/details":
		return true
	default:
		return false
	}
}

// composer encapsulates the multiline input, prompt history, and interactive "/" menu.
type composer struct {
	ta          textarea.Model
	running     bool
	slashCursor int
	slashScroll int
	history     []string
	histIdx     int
}

const (
	defaultPlaceholderWide   = "Ask axle to summarize, organize, analyze, or draft…"
	defaultPlaceholderNarrow = "Ask axle anything…"
)

func newComposer(th Theme) composer {
	ta := textarea.New()
	ta.Placeholder = defaultPlaceholderWide
	ta.ShowLineNumbers = false
	ta.Prompt = "› "
	ta.SetHeight(1)
	ta.SetWidth(74)
	ta.SetVirtualCursor(false)
	ta.SetStyles(th.TextAreaStyles())
	ta.KeyMap.InsertNewline.SetKeys("alt+enter", "shift+enter")
	ta.Focus()
	return composer{ta: ta, histIdx: -1}
}

func (c *composer) SetTheme(th Theme) { c.ta.SetStyles(th.TextAreaStyles()) }
func (c *composer) SetWidth(w int) {
	c.ta.SetWidth(max(w-6, 24))
	if !c.running {
		c.ta.Placeholder = idlePlaceholderForWidth(w)
	}
}
func (c *composer) SetPlaceholder(s string) { c.ta.Placeholder = s }

func idlePlaceholderForWidth(w int) string {
	if w > 0 && w < 64 {
		return defaultPlaceholderNarrow
	}
	return defaultPlaceholderWide
}
func (c *composer) SetRunning(running bool) {
	c.running = running
	c.slashCursor = 0
	c.slashScroll = 0
}
func (c *composer) Focus()        { c.ta.Focus() }
func (c *composer) Blur()         { c.ta.Blur() }
func (c *composer) Value() string { return c.ta.Value() }
func (c *composer) SetValue(s string) {
	c.ta.SetValue(s)
	c.ta.CursorEnd()
	c.slashCursor = 0
	c.slashScroll = 0
	c.syncHeight()
}
func (c *composer) Cursor() *tea.Cursor {
	return c.ta.Cursor()
}

func (c *composer) Reset() {
	c.ta.Reset()
	c.histIdx = -1
	c.slashCursor = 0
	c.slashScroll = 0
	c.syncHeight()
}

func (c *composer) syncHeight() {
	lines := strings.Count(c.ta.Value(), "\n") + 1
	c.ta.SetHeight(min(max(lines, 1), 6))
}

func (c *composer) matchingSlash() []slashCmd {
	val := c.ta.Value()
	if !strings.HasPrefix(val, "/") || strings.ContainsAny(val, " \n") {
		return nil
	}
	q := strings.ToLower(strings.TrimPrefix(val, "/"))
	var prefixMatches []slashCmd
	var subMatches []slashCmd
	for _, cmd := range slashCommands {
		if c.running && !isMidRunAllowedSlash(cmd.Name) {
			continue
		}
		bare := strings.ToLower(strings.TrimPrefix(cmd.Name, "/"))
		if q == "" || strings.HasPrefix(bare, q) {
			prefixMatches = append(prefixMatches, cmd)
		} else if strings.Contains(bare, q) {
			subMatches = append(subMatches, cmd)
		}
	}
	return append(prefixMatches, subMatches...)
}

// HandleKey processes input keys and returns a submitted string when Enter triggers a prompt or slash command.
func (c *composer) HandleKey(msg tea.KeyPressMsg) (submitted string, cmd tea.Cmd) {
	if matches := c.matchingSlash(); len(matches) > 0 {
		if c.slashCursor >= len(matches) {
			c.slashCursor = len(matches) - 1
		}
		switch msg.String() {
		case "up", "ctrl+p", "shift+tab":
			c.slashCursor = (c.slashCursor - 1 + len(matches)) % len(matches)
			return "", nil
		case "down", "ctrl+n":
			c.slashCursor = (c.slashCursor + 1) % len(matches)
			return "", nil
		case "pgup":
			c.slashCursor = max(c.slashCursor-5, 0)
			return "", nil
		case "pgdown":
			c.slashCursor = min(c.slashCursor+5, len(matches)-1)
			return "", nil
		case "tab":
			name := matches[c.slashCursor].Name
			if name == "/session-rename" || name == "/session-fork" || name == "/context-dump" {
				name += " "
			}
			c.ta.SetValue(name)
			c.ta.CursorEnd()
			c.slashCursor = 0
			c.slashScroll = 0
			return "", nil
		case "esc":
			c.Reset()
			return "", nil
		case "enter":
			chosen := matches[c.slashCursor].Name
			c.Reset()
			return chosen, nil
		}
	}

	if !strings.Contains(c.ta.Value(), "\n") && len(c.history) > 0 {
		switch msg.Code {
		case tea.KeyUp:
			if c.ta.Value() == "" || c.histIdx >= 0 {
				if c.histIdx < 0 {
					c.histIdx = len(c.history) - 1
				} else if c.histIdx > 0 {
					c.histIdx--
				}
				c.ta.SetValue(c.history[c.histIdx])
				c.ta.CursorEnd()
				c.syncHeight()
				return "", nil
			}
		case tea.KeyDown:
			if c.histIdx >= 0 {
				if c.histIdx < len(c.history)-1 {
					c.histIdx++
					c.ta.SetValue(c.history[c.histIdx])
					c.ta.CursorEnd()
				} else {
					c.Reset()
				}
				c.syncHeight()
				return "", nil
			}
		}
	}

	if msg.Code == tea.KeyEnter && msg.Mod == 0 {
		raw := strings.TrimSpace(c.ta.Value())
		if raw == "" {
			return "", nil
		}
		c.Reset()
		if !strings.HasPrefix(raw, "/") {
			c.history = append(c.history, raw)
		}
		return raw, nil
	}

	prev := c.ta.Value()
	c.ta, cmd = c.ta.Update(msg)
	if c.ta.Value() != prev {
		c.slashCursor = 0
		c.slashScroll = 0
		if c.histIdx >= 0 && c.ta.Value() != c.history[c.histIdx] {
			c.histIdx = -1
		}
	}
	c.syncHeight()
	return "", cmd
}

func (c *composer) UpdateNonKey(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	c.ta, cmd = c.ta.Update(msg)
	c.syncHeight()
	return cmd
}

// View renders the optional slash menu above the input box and returns the relative cursor.
func (c *composer) View(th Theme, width, height int) (string, *tea.Cursor) {
	var sections []string
	prefixRows := 0
	if matches := c.matchingSlash(); len(matches) > 0 {
		menu := c.renderSlashMenu(matches, th, width, height)
		sections = append(sections, menu)
		prefixRows += strings.Count(menu, "\n") + 1
	}
	boxW := max(width-2, 30)
	sections = append(sections, th.InputFocused.Width(boxW).Render(c.ta.View()))

	var cur *tea.Cursor
	if tc := c.ta.Cursor(); tc != nil {
		tc.Position.X += 2              // left border (1) + left padding (1)
		tc.Position.Y += prefixRows + 1 // menu rows + top border (1)
		cur = tc
	}
	return strings.Join(sections, "\n"), cur
}

func (c *composer) renderSlashMenu(matches []slashCmd, th Theme, width, height int) string {
	cur := min(c.slashCursor, len(matches)-1)
	boxW := min(max(width-2, 46), 84)
	if width > 0 && boxW > width {
		boxW = width
	}
	innerW := max(boxW-4, 24)
	descMax := max(innerW-22, 10)

	maxRows := 12
	if height > 0 {
		maxRows = min(max(height-8, 5), 14)
	}
	// Keep scroll viewport stable when moving up/down so the menu never jumps abruptly.
	if len(matches) <= maxRows {
		c.slashScroll = 0
	} else {
		if cur < c.slashScroll {
			c.slashScroll = cur
		} else if cur >= c.slashScroll+maxRows {
			c.slashScroll = cur - maxRows + 1
		}
		maxStart := len(matches) - maxRows
		if c.slashScroll > maxStart {
			c.slashScroll = maxStart
		}
		if c.slashScroll < 0 {
			c.slashScroll = 0
		}
	}
	start := c.slashScroll
	end := min(len(matches), start+maxRows)

	rows := make([]string, 0, (end-start)+2)
	for i := start; i < end; i++ {
		cmd := matches[i]
		prefix := "  "
		name := th.Accent.Render(fmt.Sprintf("%-18s", cmd.Name))
		if i == cur {
			prefix = th.Accent.Render("▸ ")
			name = th.PickerActive.Render(fmt.Sprintf("%-18s", cmd.Name))
		}
		desc := truncateDisplay(cmd.Desc, descMax)
		line := fmt.Sprintf("%s%s %s", prefix, name, th.Muted.Render(desc))
		rows = append(rows, ansi.Truncate(line, innerW, "…"))
	}
	footer := "  ↑/↓ move · Tab complete · Enter run · Esc close"
	if len(matches) > maxRows {
		footer = fmt.Sprintf("  %d/%d · ↑/↓ scroll · Tab complete · Enter run · Esc close", cur+1, len(matches))
	}
	rows = append(rows, th.Muted.Render(ansi.Truncate(footer, innerW, "…")))
	return th.SlashBox.Width(boxW).Render(strings.Join(rows, "\n"))
}
