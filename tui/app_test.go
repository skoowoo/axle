package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/skoowoo/axle/agent"
)

func TestPickerUpDownWrapAndSelect(t *testing.T) {
	p := NewPicker(PickerModel, "Select Model", []PickerItem{
		{ID: "deepseek/deepseek-chat", Title: "deepseek/deepseek-chat"},
		{ID: "deepseek/deepseek-flash", Title: "deepseek/deepseek-flash", Current: true},
		{ID: "deepseek/deepseek-v4-pro", Title: "deepseek/deepseek-v4-pro"},
	})
	if p.Cursor != 1 {
		t.Fatalf("expected cursor on current item 1, got %d", p.Cursor)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if p.Cursor != 2 {
		t.Fatalf("expected cursor 2 after Down, got %d", p.Cursor)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if p.Cursor != 0 {
		t.Fatalf("expected wrap to 0, got %d", p.Cursor)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if p.Cursor != 2 {
		t.Fatalf("expected wrap to 2, got %d", p.Cursor)
	}

	_, closed := p.Update(tea.KeyPressMsg{Text: "pro"})
	if closed || len(p.Filtered) != 1 || p.Filtered[0].ID != "deepseek/deepseek-v4-pro" {
		t.Fatalf("expected filtered pro model, got %+v", p.Filtered)
	}
	chosen, closed := p.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !closed || chosen == nil || chosen.ID != "deepseek/deepseek-v4-pro" {
		t.Fatalf("expected selected pro model, got chosen=%+v closed=%v", chosen, closed)
	}
}

func TestSlashMenuNavigationAndExecute(t *testing.T) {
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "safe"})
	app.cachedModels = []agent.ModelInfo{
		{ID: "deepseek/deepseek-flash", Label: "DeepSeek Flash"},
	}

	m, _ := app.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	app = m.(*App)
	if len(app.composer.matchingSlash()) == 0 {
		t.Fatalf("expected slash menu active")
	}

	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	app = m.(*App)
	if app.composer.slashCursor != 1 {
		t.Fatalf("expected slashCursor=1, got %d", app.composer.slashCursor)
	}
	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	app = m.(*App)
	if app.composer.slashCursor != 0 {
		t.Fatalf("expected slashCursor=0, got %d", app.composer.slashCursor)
	}

	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = m.(*App)
	if app.picker == nil || app.picker.Kind != PickerModel {
		t.Fatalf("expected Model Picker opened, got %+v", app.picker)
	}
}

func TestAppApprovalHandshake(t *testing.T) {
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "safe"})
	replyCh := make(chan approvalDecision, 1)

	m, _ := app.Update(approvalReqMsg{
		Call:    agent.ToolCall{ID: "c1", Name: "bash"},
		Reason:  "requires approval",
		ReplyCh: replyCh,
	})
	app = m.(*App)
	if app.run.pending == nil {
		t.Fatalf("expected pending approval")
	}

	m, _ = app.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	app = m.(*App)
	if app.run.pending != nil {
		t.Fatalf("expected pending approval cleared")
	}
	dec := <-replyCh
	if !dec.Allowed || !dec.AllowSession {
		t.Fatalf("expected allow+session decision, got %+v", dec)
	}
}

func TestFormatToolSummary(t *testing.T) {
	if got := formatToolSummary("bash", []byte(`{"command":"git status -s"}`), "/repo"); got != "git status -s" {
		t.Fatalf("bash summary = %q", got)
	}
	if got := formatToolSummary("read", []byte(`{"path":"/repo/provider/presets.go","offset":10,"limit":20}`), "/repo"); got != "provider/presets.go:10-29" {
		t.Fatalf("read summary = %q", got)
	}
	if got := formatToolSummary("grep", []byte(`{"pattern":"NewDeepSeek","path":"/repo/provider"}`), "/repo"); got != `"NewDeepSeek" in provider` {
		t.Fatalf("grep summary = %q", got)
	}
}

func TestHardwareCursorForIME(t *testing.T) {
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "safe"})
	v1 := app.View()
	if v1.Cursor == nil {
		t.Fatalf("expected hardware cursor to be set for IME anchoring")
	}
	if v1.Cursor.Position.Y != 1 || v1.Cursor.Position.X < 4 {
		t.Fatalf("unexpected idle cursor pos: %+v", v1.Cursor.Position)
	}
	m, _ := app.Update(cursorSyncMsg{})
	v2 := m.(*App).View()
	if v1.Content == v2.Content {
		t.Fatalf("expected cursorSyncMsg to break viewEquals short-circuit")
	}
}
