package tui

import "strings"

type transcriptKind int

const (
	transcriptPlain transcriptKind = iota
	transcriptMarkdown
	transcriptUser
)

// transcriptEntry stores source text so a resize can redraw the same block
// at the new width. Rendered borders and tables are never reused as source.
type transcriptEntry struct {
	kind transcriptKind
	text string
}

func plainEntry(s string) transcriptEntry {
	return transcriptEntry{kind: transcriptPlain, text: s}
}

func markdownEntry(s string) transcriptEntry {
	return transcriptEntry{kind: transcriptMarkdown, text: s}
}

func userEntry(s string) transcriptEntry {
	return transcriptEntry{kind: transcriptUser, text: s}
}

func (e transcriptEntry) render(th Theme, width int) string {
	switch e.kind {
	case transcriptMarkdown:
		return RenderMarkdown(e.text, th, width)
	case transcriptUser:
		return renderUserBar(e.text, th, width)
	default:
		return fitPrintBlock(e.text, width)
	}
}

func renderTranscript(entries []transcriptEntry, th Theme, width int) string {
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		if text := strings.TrimRight(entry.render(th, width), "\n"); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func transcriptLines(entries []transcriptEntry, live string, th Theme, width int) []string {
	var lines []string
	if rendered := renderTranscript(entries, th, width); rendered != "" {
		lines = append(lines, strings.Split(rendered, "\n")...)
	}
	if live != "" {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, strings.Split(live, "\n")...)
	}
	return lines
}

// viewportSlice returns the visible window of lines. offset is the first
// visible line. follow pins the window to the tail.
func viewportSlice(lines []string, height, offset int, follow bool) ([]string, int, bool) {
	if height <= 0 {
		return nil, 0, follow
	}
	if len(lines) <= height {
		return lines, 0, true
	}
	maxOffset := len(lines) - height
	if follow {
		offset = maxOffset
	}
	if offset < 0 {
		offset = 0
	}
	if offset > maxOffset {
		offset = maxOffset
	}
	return lines[offset : offset+height], offset, offset == maxOffset
}
