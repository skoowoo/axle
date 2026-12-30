package tui

import (
	"os"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type Theme struct {
	IsDark               bool
	Accent               lipgloss.Style
	Muted                lipgloss.Style
	Bold                 lipgloss.Style
	Success              lipgloss.Style
	Warning              lipgloss.Style
	Danger               lipgloss.Style
	Thought              lipgloss.Style
	UserBar              lipgloss.Style
	CodeInline           lipgloss.Style
	CodeBlock            lipgloss.Style
	Heading              lipgloss.Style
	InputBox             lipgloss.Style
	InputFocused         lipgloss.Style
	ApprovalBox          lipgloss.Style
	DangerBox            lipgloss.Style
	DangerBadge          lipgloss.Style
	QuestionBox          lipgloss.Style
	PickerBox            lipgloss.Style
	PickerActive         lipgloss.Style
	SlashBox             lipgloss.Style
	WelcomeBox           lipgloss.Style
	StatusBar            lipgloss.Style
	Badge                lipgloss.Style
	PermissionReadOnly   lipgloss.Style
	PermissionSupervised lipgloss.Style
	PermissionStandard   lipgloss.Style
	PermissionPermissive lipgloss.Style
}

func DetectDarkBackground() bool {
	return lipgloss.HasDarkBackground(os.Stdin, os.Stdout)
}

func NewTheme(isDark bool) Theme {
	ld := lipgloss.LightDark(isDark)

	accent := ld(lipgloss.Color("#0284C7"), lipgloss.Color("#38BDF8"))   // sky blue
	muted := ld(lipgloss.Color("#6B7280"), lipgloss.Color("#9CA3AF"))    // cool gray
	border := ld(lipgloss.Color("#D1D5DB"), lipgloss.Color("#374151"))   // subtle border
	focusBdr := ld(lipgloss.Color("#0284C7"), lipgloss.Color("#38BDF8")) // focused border
	success := ld(lipgloss.Color("#15803D"), lipgloss.Color("#4ADE80"))  // green
	warning := ld(lipgloss.Color("#B45309"), lipgloss.Color("#FBBF24"))  // amber
	danger := ld(lipgloss.Color("#DC2626"), lipgloss.Color("#F87171"))   // red
	codeBg := ld(lipgloss.Color("#F3F4F6"), lipgloss.Color("#1F2937"))   // subtle code surface
	codeFg := ld(lipgloss.Color("#111827"), lipgloss.Color("#E5E7EB"))   // crisp code text
	badgeBg := ld(lipgloss.Color("#E5E7EB"), lipgloss.Color("#374151"))
	badgeFg := ld(lipgloss.Color("#374151"), lipgloss.Color("#D1D5DB"))
	roBg := ld(lipgloss.Color("#DCFCE7"), lipgloss.Color("#14532D"))
	roFg := ld(lipgloss.Color("#166534"), lipgloss.Color("#86EFAC"))
	supBg := ld(lipgloss.Color("#FEF3C7"), lipgloss.Color("#78350F"))
	supFg := ld(lipgloss.Color("#92400E"), lipgloss.Color("#FDE68A"))
	stdBg := ld(lipgloss.Color("#E0F2FE"), lipgloss.Color("#0C4A6E"))
	stdFg := ld(lipgloss.Color("#075985"), lipgloss.Color("#7DD3FC"))
	permBg := ld(lipgloss.Color("#FEE2E2"), lipgloss.Color("#7F1D1D"))
	permFg := ld(lipgloss.Color("#991B1B"), lipgloss.Color("#FCA5A5"))

	return Theme{
		IsDark:  isDark,
		Accent:  lipgloss.NewStyle().Foreground(accent),
		Muted:   lipgloss.NewStyle().Foreground(muted),
		Bold:    lipgloss.NewStyle().Bold(true),
		Success: lipgloss.NewStyle().Foreground(success),
		Warning: lipgloss.NewStyle().Foreground(warning),
		Danger:  lipgloss.NewStyle().Foreground(danger),
		Thought: lipgloss.NewStyle().Foreground(muted).Italic(true),
		UserBar: lipgloss.NewStyle().
			Border(lipgloss.Border{Left: "▎"}, false, false, false, true).
			BorderForeground(accent).
			PaddingLeft(1),
		CodeInline: lipgloss.NewStyle().Background(codeBg).Foreground(codeFg),
		CodeBlock: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Padding(0, 1),
		Heading: lipgloss.NewStyle().Bold(true).Foreground(accent),
		InputBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Padding(0, 1),
		InputFocused: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(focusBdr).
			Padding(0, 1),
		ApprovalBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(warning).
			Padding(0, 1),
		DangerBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(danger).
			Padding(0, 1),
		DangerBadge: lipgloss.NewStyle().
			Background(danger).
			Foreground(lipgloss.Color("#FFFFFF")).
			Bold(true).
			Padding(0, 1),
		QuestionBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(accent).
			Padding(0, 1),
		PickerBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(focusBdr).
			Padding(0, 1),
		PickerActive: lipgloss.NewStyle().Bold(true).Foreground(accent),
		SlashBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Padding(0, 1),
		WelcomeBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(border).
			Padding(0, 1),
		StatusBar: lipgloss.NewStyle().Foreground(muted),
		Badge:     lipgloss.NewStyle().Background(badgeBg).Foreground(badgeFg).Padding(0, 1),
		PermissionReadOnly: lipgloss.NewStyle().
			Background(roBg).
			Foreground(roFg).
			Bold(true).
			Padding(0, 1),
		PermissionSupervised: lipgloss.NewStyle().
			Background(supBg).
			Foreground(supFg).
			Bold(true).
			Padding(0, 1),
		PermissionStandard: lipgloss.NewStyle().
			Background(stdBg).
			Foreground(stdFg).
			Bold(true).
			Padding(0, 1),
		PermissionPermissive: lipgloss.NewStyle().
			Background(permBg).
			Foreground(permFg).
			Bold(true).
			Padding(0, 1),
	}
}

func DefaultTheme() Theme {
	return NewTheme(DetectDarkBackground())
}

// TextAreaStyles builds transparent, theme-adaptive textarea styles without dark background bars.
func (t Theme) TextAreaStyles() textarea.Styles {
	ld := lipgloss.LightDark(t.IsDark)
	accent := ld(lipgloss.Color("#0284C7"), lipgloss.Color("#38BDF8"))
	muted := ld(lipgloss.Color("#9CA3AF"), lipgloss.Color("#6B7280"))
	selBg := ld(lipgloss.Color("#DBEAFE"), lipgloss.Color("#1E3A5F"))

	state := textarea.StyleState{
		Base:        lipgloss.NewStyle(),
		Text:        lipgloss.NewStyle(),
		CursorLine:  lipgloss.NewStyle(), // transparent — never draw an opaque bar
		EndOfBuffer: lipgloss.NewStyle(),
		Placeholder: lipgloss.NewStyle().Foreground(muted),
		Prompt:      lipgloss.NewStyle().Foreground(accent).Bold(true),
		Selection:   lipgloss.NewStyle().Background(selBg),
	}
	blurred := state
	blurred.Prompt = lipgloss.NewStyle().Foreground(muted)

	return textarea.Styles{
		Focused: state,
		Blurred: blurred,
		Cursor: textarea.CursorStyle{
			Color: accent,
			Shape: tea.CursorBar,
			Blink: true,
		},
	}
}
