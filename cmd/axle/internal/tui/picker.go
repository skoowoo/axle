package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type PickerKind string

const (
	PickerModel          PickerKind = "model"
	PickerPermissionMode PickerKind = "permission-mode"
	PickerSession        PickerKind = "session"
	PickerReasoning      PickerKind = "reasoning"
	PickerSkill          PickerKind = "skill"
	PickerMCP            PickerKind = "mcp"
)

type PickerItem struct {
	ID      string
	Title   string
	Meta    string
	Current bool
	Payload any
}

type Picker struct {
	Kind     PickerKind
	Title    string
	Items    []PickerItem
	Filtered []PickerItem
	Query    string
	Cursor   int
	Scroll   int
	MaxRows  int
}

func NewPicker(kind PickerKind, title string, items []PickerItem) *Picker {
	p := &Picker{
		Kind:    kind,
		Title:   title,
		Items:   items,
		MaxRows: 10,
	}
	p.applyFilter()
	for i, it := range p.Filtered {
		if it.Current {
			p.Cursor = i
			break
		}
	}
	return p
}

func (p *Picker) applyFilter() {
	q := strings.ToLower(strings.TrimSpace(p.Query))
	p.Filtered = p.Filtered[:0]
	for _, it := range p.Items {
		if q == "" ||
			strings.Contains(strings.ToLower(it.ID), q) ||
			strings.Contains(strings.ToLower(it.Title), q) ||
			strings.Contains(strings.ToLower(it.Meta), q) {
			p.Filtered = append(p.Filtered, it)
		}
	}
	if p.Cursor >= len(p.Filtered) {
		p.Cursor = max(0, len(p.Filtered)-1)
	}
	p.Scroll = 0
}

// Paste appends sanitized pasted text to the filter query.
func (p *Picker) Paste(text string) {
	if s := sanitizeSingleLinePaste(text); s != "" {
		p.Query += s
		p.applyFilter()
	}
}

func (p *Picker) moveUp() {
	if len(p.Filtered) == 0 {
		return
	}
	p.Cursor--
	if p.Cursor < 0 {
		p.Cursor = len(p.Filtered) - 1
	}
}

func (p *Picker) moveDown() {
	if len(p.Filtered) == 0 {
		return
	}
	p.Cursor++
	if p.Cursor >= len(p.Filtered) {
		p.Cursor = 0
	}
}

func (p *Picker) Update(msg tea.KeyPressMsg) (selected *PickerItem, closed bool) {
	switch msg.Code {
	case tea.KeyEsc:
		return nil, true
	case tea.KeyUp:
		p.moveUp()
		return nil, false
	case tea.KeyDown:
		p.moveDown()
		return nil, false
	case tea.KeyEnter:
		if len(p.Filtered) > 0 && p.Cursor < len(p.Filtered) {
			chosen := p.Filtered[p.Cursor]
			return &chosen, true
		}
		return nil, true
	case tea.KeyBackspace:
		r := []rune(p.Query)
		if len(r) > 0 {
			p.Query = string(r[:len(r)-1])
			p.applyFilter()
		}
		return nil, false
	}

	switch msg.String() {
	case "ctrl+c":
		return nil, true
	case "shift+tab", "ctrl+p":
		p.moveUp()
		return nil, false
	case "tab", "ctrl+n":
		p.moveDown()
		return nil, false
	case "pgup":
		if len(p.Filtered) > 0 {
			p.Cursor = max(p.Cursor-5, 0)
		}
		return nil, false
	case "pgdown":
		if len(p.Filtered) > 0 {
			p.Cursor = min(p.Cursor+5, len(p.Filtered)-1)
		}
		return nil, false
	}

	if msg.Text != "" {
		p.Query += msg.Text
		p.applyFilter()
	}
	return nil, false
}

func (p *Picker) View(th Theme, width int, height ...int) string {
	var sb strings.Builder
	boxW := cappedBoxWidth(width, 88)
	innerWidth := max(boxW-4, 1)
	countLabel := fmt.Sprintf("%d", len(p.Filtered))
	if len(p.Filtered) > 0 {
		countLabel = fmt.Sprintf("%d/%d", p.Cursor+1, len(p.Filtered))
	}
	title := ansi.Truncate(th.Bold.Render(p.Title)+" "+th.Muted.Render("("+countLabel+")"), innerWidth, "…")
	sb.WriteString(title + "\n")
	if p.Query == "" {
		sb.WriteString(ansi.Truncate(th.Accent.Render("⌕")+" "+th.Muted.Render("type to filter…"), innerWidth, "…") + "\n")
	} else {
		sb.WriteString(ansi.Truncate(th.Accent.Render("⌕")+" "+p.Query, innerWidth, "…") + "\n")
	}
	maxRows := p.MaxRows
	if maxRows <= 0 {
		maxRows = 10
	}
	if len(height) > 0 && height[0] > 0 {
		maxRows = min(maxRows, max(height[0]-8, 4))
	}

	if len(p.Filtered) == 0 {
		sb.WriteString(th.Muted.Render("  (no matches)") + "\n")
	} else {
		if len(p.Filtered) <= maxRows {
			p.Scroll = 0
		} else {
			if p.Cursor < p.Scroll {
				p.Scroll = p.Cursor
			} else if p.Cursor >= p.Scroll+maxRows {
				p.Scroll = p.Cursor - maxRows + 1
			}
			maxStart := len(p.Filtered) - maxRows
			if p.Scroll > maxStart {
				p.Scroll = maxStart
			}
			if p.Scroll < 0 {
				p.Scroll = 0
			}
		}
		start := p.Scroll
		end := min(len(p.Filtered), start+maxRows)
		for i := start; i < end; i++ {
			it := p.Filtered[i]
			prefix := "  "
			title := it.Title
			if i == p.Cursor {
				prefix = th.Accent.Render("▸ ")
				title = th.PickerActive.Render(it.Title)
			}
			mark := ""
			markW := 0
			if it.Current {
				mark = " " + th.Success.Render("●")
				markW = 2
			}
			meta := ""
			if it.Meta != "" {
				avail := innerWidth - 2 - lipgloss.Width(it.Title) - 2 - markW
				if avail > 8 {
					meta = "  " + th.Muted.Render(truncateDisplay(it.Meta, avail))
				}
			}
			sb.WriteString(ansi.Truncate(prefix+title+meta+mark, innerWidth, "…") + "\n")
		}
	}
	sb.WriteString(th.Muted.Render(ansi.Truncate("↑/↓/Tab move · Enter select · Esc cancel", innerWidth, "…")))
	return th.PickerBox.Width(boxW).Render(sb.String())
}

// CursorPos returns the hardware cursor position inside the picker filter line (for IME anchoring).
func (p *Picker) CursorPos() *tea.Cursor {
	x := lipgloss.Width("⌕ ") + lipgloss.Width(p.Query)
	c := tea.NewCursor(x, 1) // row 0 is title, row 1 is filter input
	c.Shape = tea.CursorBar
	c.Blink = true
	return c
}
