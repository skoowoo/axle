package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestWelcomeCardContextualSuggestionsAndTabFill(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"q4.csv", "expenses.json", "notes.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	app := NewApp(Config{
		Cwd:            dir,
		Model:          "deepseek/deepseek-flash",
		PermissionMode: "readonly",
	})
	view := ansi.Strip(app.View().Content)
	if !strings.Contains(view, "AI Workbench") || !strings.Contains(view, "Read-only") || !strings.Contains(view, "2 data") {
		t.Fatalf("expected contextual Welcome Card with data glance and permission badge:\n%s", view)
	}
	if !strings.Contains(view, "Analyze the data files here") {
		t.Fatalf("expected data-focused starter suggestion:\n%s", view)
	}

	// Tab cycles through starter prompts; Esc clears unmodified suggestion.
	m, _ := app.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	app = m.(*App)
	if app.composer.Value() != app.glance.Suggestions[0] {
		t.Fatalf("Tab #1 filled %q, want %q", app.composer.Value(), app.glance.Suggestions[0])
	}
	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	app = m.(*App)
	if app.composer.Value() != app.glance.Suggestions[1] {
		t.Fatalf("Tab #2 filled %q, want %q", app.composer.Value(), app.glance.Suggestions[1])
	}
	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	app = m.(*App)
	if app.composer.Value() != "" || app.suggestionIdx != -1 {
		t.Fatalf("Esc should clear suggestion, got val=%q idx=%d", app.composer.Value(), app.suggestionIdx)
	}

	// Temp workspace and no-workspace produce distinct contextual glances.
	tempGlance := inspectWorkspace("", false, true)
	if !strings.Contains(tempGlance.Location, "Isolated temp workspace") {
		t.Fatalf("unexpected temp glance: %+v", tempGlance)
	}
	noWSGlance := inspectWorkspace("", true, false)
	if !strings.Contains(noWSGlance.Location, "No local files mounted") {
		t.Fatalf("unexpected no-workspace glance: %+v", noWSGlance)
	}
}
