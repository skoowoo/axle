package host

import (
	"fmt"
	"strings"
)

// ReadOnlyGroup accumulates consecutive read-only tool completions so both TUI
// and headless CLI render compact exploration summaries from one state machine.
type ReadOnlyGroup struct {
	count     int
	totalMs   int64
	firstLine string
	labels    []string
}

// Reset clears the accumulated group state.
func (g *ReadOnlyGroup) Reset() {
	g.count = 0
	g.totalMs = 0
	g.firstLine = ""
	g.labels = nil
}

// Count returns the number of grouped read-only tool calls.
func (g *ReadOnlyGroup) Count() int {
	return g.count
}

// Add appends one completed read-only tool call to the group.
func (g *ReadOnlyGroup) Add(firstLine, label string, durationMs int64) {
	if g.count == 0 {
		g.firstLine = firstLine
	}
	g.count++
	g.totalMs += durationMs
	if len(g.labels) < 3 && label != "" {
		g.labels = append(g.labels, label)
	}
}

// Flush returns the single-item line (when Count == 1) or the grouped summary
// header + total duration (when Count > 1), then resets the group.
func (g *ReadOnlyGroup) Flush(maxPreview int, truncate func(string, int) string) (singleLine, header string, totalMs int64, ok bool) {
	if g.count == 0 {
		return "", "", 0, false
	}
	defer g.Reset()
	if g.count == 1 && g.firstLine != "" {
		return g.firstLine, "", g.totalMs, true
	}
	preview := strings.Join(g.labels, ", ")
	if g.count > len(g.labels) && len(g.labels) > 0 {
		preview += fmt.Sprintf(" +%d", g.count-len(g.labels))
	}
	header = fmt.Sprintf("explored %d items", g.count)
	if preview != "" {
		if truncate != nil && maxPreview > 0 {
			preview = truncate(preview, maxPreview)
		}
		header += ": " + preview
	}
	return "", header, g.totalMs, true
}
