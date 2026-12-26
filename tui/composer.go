package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
)

type slashCmd struct {
	Name string
	Desc string
}

var slashCommands = []slashCmd{
	{"/model", "Switch provider/model"},
	{"/skills", "Browse and use available skills"},
	{"/mcp", "Inspect connected MCP servers & tools"},
	{"/reasoning", "Set reasoning effort"},
	{"/permissions", "Show active agsh security policy"},
	{"/context", "Inspect prompt context & cache stats (/context dump [path])"},
	{"/resume", "Resume a previous session"},
	{"/fork", "Fork current session into a new session"},
	{"/rename", "Rename current session"},
	{"/compact", "Compact current session context"},
	{"/new", "Start a fresh session"},
	{"/clear", "Clear screen"},
	{"/help", "Show available commands"},
	{"/exit", "Quit axle"},
}

func isKnownSlashCommand(cmd string) bool {
	if cmd == "/quit" {
		return true
	}
	for _, sc := range slashCommands {
		if sc.Name == cmd {
			return true
		}
	}
	return false
}

// composer encapsulates the multiline input, prompt history, and interactive "/" menu.
type composer struct {
	ta          textarea.Model
	running     bool
	slashCursor int
	history     []string
	histIdx     int
}

func newComposer(th Theme) composer {
	ta := textarea.New()
	ta.Placeholder = "Message axle…"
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

func (c *composer) SetTheme(th Theme)       { c.ta.SetStyles(th.TextAreaStyles()) }
func (c *composer) SetWidth(w int)          { c.ta.SetWidth(max(w-6, 24)) }
func (c *composer) SetPlaceholder(s string) { c.ta.Placeholder = s }
func (c *composer) SetRunning(running bool) {
	c.running = running
	c.slashCursor = 0
}
func (c *composer) Focus()        { c.ta.Focus() }
func (c *composer) Blur()         { c.ta.Blur() }
func (c *composer) Value() string { return c.ta.Value() }
func (c *composer) SetValue(s string) {
	c.ta.SetValue(s)
	c.ta.CursorEnd()
	c.slashCursor = 0
	c.syncHeight()
}
func (c *composer) Cursor() *tea.Cursor {
	return c.ta.Cursor()
}

func (c *composer) Reset() {
	c.ta.Reset()
	c.histIdx = -1
	c.slashCursor = 0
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
	var out []slashCmd
	for _, cmd := range slashCommands {
		if c.running && cmd.Name != "/help" && cmd.Name != "/permissions" && cmd.Name != "/context" {
			continue
		}
		if strings.HasPrefix(cmd.Name, val) {
			out = append(out, cmd)
		}
	}
	return out
}

// HandleKey processes input keys and returns a submitted string when Enter triggers a prompt or slash command.
func (c *composer) HandleKey(msg tea.KeyPressMsg) (submitted string, cmd tea.Cmd) {
	if matches := c.matchingSlash(); len(matches) > 0 {
		if c.slashCursor >= len(matches) {
			c.slashCursor = len(matches) - 1
		}
		switch msg.Code {
		case tea.KeyUp:
			c.slashCursor = (c.slashCursor - 1 + len(matches)) % len(matches)
			return "", nil
		case tea.KeyDown:
			c.slashCursor = (c.slashCursor + 1) % len(matches)
			return "", nil
		case tea.KeyTab:
			name := matches[c.slashCursor].Name
			if name == "/rename" || name == "/fork" {
				name += " "
			}
			c.ta.SetValue(name)
			c.ta.CursorEnd()
			c.slashCursor = 0
			return "", nil
		case tea.KeyEsc:
			c.Reset()
			return "", nil
		case tea.KeyEnter:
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
func (c *composer) View(th Theme, width int) (string, *tea.Cursor) {
	var sections []string
	prefixRows := 0
	if matches := c.matchingSlash(); len(matches) > 0 {
		menu := c.renderSlashMenu(matches, th, width)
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

func (c *composer) renderSlashMenu(matches []slashCmd, th Theme, width int) string {
	cur := min(c.slashCursor, len(matches)-1)
	rows := make([]string, 0, len(matches)+1)
	for i, cmd := range matches {
		prefix := "  "
		name := th.Accent.Render(fmt.Sprintf("%-12s", cmd.Name))
		if i == cur {
			prefix = th.Accent.Render("▸ ")
			name = th.PickerActive.Render(fmt.Sprintf("%-12s", cmd.Name))
		}
		rows = append(rows, fmt.Sprintf("%s%s %s", prefix, name, th.Muted.Render(cmd.Desc)))
	}
	rows = append(rows, th.Muted.Render("  ↑/↓ move · Tab complete · Enter run · Esc close"))
	boxW := min(max(width-2, 42), 72)
	return th.SlashBox.Width(boxW).Render(strings.Join(rows, "\n"))
}
