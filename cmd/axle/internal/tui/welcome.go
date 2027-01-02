package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

type workspaceGlance struct {
	Location    string
	Summary     string
	Suggestions []string
}

const maxGlanceEntries = 200

func inspectWorkspace(cwd string, noWorkspace, isTemp bool) workspaceGlance {
	if noWorkspace {
		return workspaceGlance{
			Location: "No local files mounted",
			Summary:  "chat & external tools only",
			Suggestions: []string{
				"Draft a concise email or memo from rough bullet points",
				"Compare options and build a structured decision matrix",
				"Break down a complex topic into an executive summary and next steps",
			},
		}
	}
	if isTemp || strings.TrimSpace(cwd) == "" {
		return workspaceGlance{
			Location: "Isolated temp workspace",
			Summary:  "safe scratchpad · cleaned up on exit",
			Suggestions: []string{
				"Turn rough notes into a clear brief, report, or meeting agenda",
				"Clean up pasted text and extract action items with owners",
				"Compare trade-offs and organize a structured decision table",
			},
		}
	}

	loc := ShortenHome(cwd)
	entries, err := os.ReadDir(cwd)
	if err != nil {
		return workspaceGlance{
			Location: loc,
			Suggestions: []string{
				"Give me a quick overview of what is in this folder",
				"Organize these files and propose a clean plan before making changes",
				"Turn notes or data here into a structured Markdown report",
			},
		}
	}

	var docs, data, images, otherFiles, folders int
	scanned := 0
	truncated := false
	for _, ent := range entries {
		name := ent.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" {
			continue
		}
		if scanned >= maxGlanceEntries {
			truncated = true
			break
		}
		scanned++
		if ent.IsDir() {
			folders++
			continue
		}
		switch classifyGlanceExt(strings.ToLower(filepath.Ext(name))) {
		case "doc":
			docs++
		case "data":
			data++
		case "image":
			images++
		default:
			otherFiles++
		}
	}

	totalFiles := docs + data + images + otherFiles
	summary := formatGlanceSummary(totalFiles, folders, docs, data, images, truncated)
	suggestions := chooseGlanceSuggestions(totalFiles, folders, docs, data, images)
	return workspaceGlance{
		Location:    loc,
		Summary:     summary,
		Suggestions: suggestions,
	}
}

func classifyGlanceExt(ext string) string {
	switch ext {
	case ".md", ".markdown", ".txt", ".pdf", ".doc", ".docx", ".rtf", ".org", ".rst", ".pages", ".odt":
		return "doc"
	case ".csv", ".tsv", ".json", ".jsonl", ".ndjson", ".xlsx", ".xls", ".ods", ".xml", ".yaml", ".yml", ".log", ".parquet", ".sqlite", ".db":
		return "data"
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".heic", ".heif", ".svg", ".bmp", ".tiff":
		return "image"
	default:
		return "other"
	}
}

func formatGlanceSummary(files, folders, docs, data, images int, truncated bool) string {
	if files == 0 && folders == 0 {
		return "empty folder"
	}
	plus := ""
	if truncated {
		plus = "+"
	}
	var head []string
	if files > 0 {
		unit := "files"
		if files == 1 && !truncated {
			unit = "file"
		}
		head = append(head, fmt.Sprintf("%d%s %s", files, plus, unit))
	}
	if folders > 0 {
		unit := "folders"
		if folders == 1 && !truncated {
			unit = "folder"
		}
		head = append(head, fmt.Sprintf("%d %s", folders, unit))
	}

	var buckets []string
	if docs > 0 {
		unit := "docs"
		if docs == 1 {
			unit = "doc"
		}
		buckets = append(buckets, fmt.Sprintf("%d %s", docs, unit))
	}
	if data > 0 {
		buckets = append(buckets, fmt.Sprintf("%d data", data))
	}
	if images > 0 {
		unit := "images"
		if images == 1 {
			unit = "image"
		}
		buckets = append(buckets, fmt.Sprintf("%d %s", images, unit))
	}
	if len(buckets) > 0 {
		return strings.Join(head, ", ") + " · " + strings.Join(buckets, ", ")
	}
	return strings.Join(head, ", ")
}

func chooseGlanceSuggestions(files, folders, docs, data, images int) []string {
	switch {
	case data > 0 && data >= docs:
		return []string{
			"Analyze the data files here and summarize key patterns and anomalies",
			"Extract and clean the key records here into a structured table or JSON",
			"Review these files and draft a concise findings report",
		}
	case docs > 0:
		return []string{
			"Summarize the documents here with key takeaways and open questions",
			"Check these notes for duplicates, gaps, or conflicting details",
			"Propose a cleaner folder and naming plan before modifying any files",
		}
	case images > 0 && files > 0:
		return []string{
			"Inventory the files here and propose clear, consistent names",
			"Build a clean Markdown catalog of everything in this folder",
			"Suggest a tidy folder structure before moving any files",
		}
	case files == 0 && folders == 0:
		return []string{
			"Draft a structured report, proposal, or meeting summary",
			"Create a checklist or project plan and save it as Markdown here",
			"Help me compare options and build a clear decision table",
		}
	default:
		return []string{
			"Inspect this folder and give me a clear high-level overview",
			"Propose a cleaner organization plan before making any changes",
			"Turn the notes or data here into a polished Markdown summary",
		}
	}
}

func (a *App) renderWelcomeCard(width int) string {
	return a.renderWelcomeCardSized(width, true)
}

func (a *App) renderWelcomeCardCompact(width int) string {
	return a.renderWelcomeCardSized(width, false)
}

func (a *App) renderWelcomeCardSized(width int, suggestions bool) string {
	boxW := cappedBoxWidth(width, 88)
	innerW := max(boxW-4, 1)

	var sb strings.Builder

	// Title row: brand on left, live permission mode badge on right.
	leftTitle := a.theme.Bold.Render("axle") + " " + a.theme.Muted.Render("· AI Workbench")
	badge := renderPermissionModeBadge(a.cfg.PermissionMode, a.theme)
	titleWidth := ansi.StringWidth(leftTitle) + ansi.StringWidth(badge)
	if titleWidth+2 <= innerW {
		sb.WriteString(leftTitle + strings.Repeat(" ", innerW-titleWidth) + badge + "\n\n")
	} else {
		sb.WriteString(ansi.Truncate(leftTitle, innerW, "…") + "\n\n")
	}

	// Workspace row: preserve the trailing folder name and file glance summary when paths are long.
	availWS := max(innerW-11, 1)
	wsText := formatWorkspaceLine(a.glance.Location, a.glance.Summary, availWS, a.theme)
	sb.WriteString(a.theme.Muted.Render("Workspace  ") + wsText + "\n")

	// Permission mode + capabilities row
	_, modeDesc, _ := permissionModeDisplay(a.cfg.PermissionMode)
	modelLabel := shortModelLabel(a.cfg.Model)
	if modelLabel == "" {
		modelLabel = "not configured"
	}
	readyParts := []string{modelLabel, modeDesc}
	if a.skillCount > 0 {
		unit := "skills"
		if a.skillCount == 1 {
			unit = "skill"
		}
		readyParts = append(readyParts, fmt.Sprintf("%d %s", a.skillCount, unit))
	}
	if a.mcpConnected > 0 {
		readyParts = append(readyParts, fmt.Sprintf("%d MCP", a.mcpConnected))
	}
	readyLine := strings.Join(readyParts, " · ")
	sb.WriteString(a.theme.Muted.Render("Ready      ") + ansi.Truncate(readyLine, max(innerW-11, 1), "…") + "\n")

	// Optional startup warnings (kept subtle and scannable inside the card).
	for _, note := range a.welcomeNotices {
		sb.WriteString(a.theme.Warning.Render("Note       "+truncateDisplay(note, max(innerW-11, 1))) + "\n")
	}

	// Contextual starter ideas
	if suggestions && len(a.glance.Suggestions) > 0 {
		sb.WriteByte('\n')
		sb.WriteString(a.theme.Bold.Render("Try asking") + " " + a.theme.Muted.Render("(Tab to fill · Shift+Tab permission mode)") + "\n")
		for i, s := range a.glance.Suggestions {
			bullet := a.theme.Muted.Render("· ")
			text := a.theme.Muted.Render(truncateDisplay(s, max(innerW-4, 1)))
			if a.suggestionIdx == i {
				bullet = a.theme.Accent.Render("▸ ")
				text = a.theme.PickerActive.Render(truncateDisplay(s, max(innerW-4, 1)))
			}
			sb.WriteString(" " + bullet + text + "\n")
		}
	}

	return a.theme.WelcomeBox.Width(boxW).Render(strings.TrimRight(sb.String(), "\n"))
}

func formatWorkspaceLine(loc, summary string, maxCells int, th Theme) string {
	if summary == "" {
		return shortenPathLeft(loc, maxCells)
	}
	plainSum := "  (" + summary + ")"
	if ansi.StringWidth(loc)+ansi.StringWidth(plainSum) <= maxCells {
		return loc + th.Muted.Render(plainSum)
	}
	sumW := ansi.StringWidth(plainSum)
	locBudget := maxCells - sumW
	if locBudget >= 14 {
		return shortenPathLeft(loc, locBudget) + th.Muted.Render(plainSum)
	}
	// Very narrow terminal: keep compact path and truncate summary gracefully.
	locPart := shortenPathLeft(loc, max(maxCells/2, 12))
	rem := maxCells - ansi.StringWidth(locPart)
	if rem > 6 {
		return locPart + th.Muted.Render(ansi.Truncate(plainSum, rem, "…)"))
	}
	return locPart
}

// shortenPathLeft preserves the most meaningful trailing path segments (e.g. "…/parent/dir")
// instead of truncating the folder name off the right end.
func shortenPathLeft(p string, maxCells int) string {
	if maxCells <= 4 || ansi.StringWidth(p) <= maxCells {
		return p
	}
	sep := string(filepath.Separator)
	if strings.Contains(p, sep) {
		parts := strings.Split(p, sep)
		tail := parts[len(parts)-1]
		for i := len(parts) - 2; i >= 0; i-- {
			candidate := "…" + sep + parts[i] + sep + tail
			if ansi.StringWidth(candidate) > maxCells {
				break
			}
			tail = parts[i] + sep + tail
		}
		short := "…" + sep + tail
		if ansi.StringWidth(short) <= maxCells {
			return short
		}
		return ansi.Truncate(short, maxCells, "…")
	}
	return ansi.Truncate(p, maxCells, "…")
}
