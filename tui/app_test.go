package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/skoowoo/axle/runtime"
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
	app.cachedModels = []runtime.ModelInfo{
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
		Call:       runtime.ToolCall{ID: "c1", Name: "bash", Input: []byte(`{"command":"go test ./..."}`)},
		Reason:     "go test requires approval",
		ScopeKey:   "bash:go test",
		ScopeLabel: "go test",
		ReplyCh:    replyCh,
	})
	app = m.(*App)
	if app.run.pending == nil {
		t.Fatalf("expected pending approval")
	}
	card := app.run.renderApprovalCard("", app.theme, 80)
	if !strings.Contains(card, `allow "go test" (session)`) {
		t.Fatalf("expected command-scoped session label in approval card, got:\n%s", card)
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

	// Commands without a safe session scope (e.g. rm) must ignore 'a' and only accept y/n.
	replyCh2 := make(chan approvalDecision, 1)
	m, _ = app.Update(approvalReqMsg{
		Call:    runtime.ToolCall{ID: "c2", Name: "bash", Input: []byte(`{"command":"rm -rf build"}`)},
		Reason:  "bash command requires approval: rm",
		ReplyCh: replyCh2,
	})
	app = m.(*App)
	card2 := app.run.renderApprovalCard("", app.theme, 80)
	if strings.Contains(card2, "(session)") {
		t.Fatalf("did not expect session allow option for un-scoped bash command, got:\n%s", card2)
	}
	m, _ = app.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	app = m.(*App)
	if app.run.pending == nil {
		t.Fatalf("expected 'a' to be ignored when ScopeLabel is empty")
	}
	m, _ = app.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	app = m.(*App)
	if app.run.pending != nil {
		t.Fatalf("expected 'y' to resolve approval")
	}
	dec2 := <-replyCh2
	if !dec2.Allowed || dec2.AllowSession {
		t.Fatalf("expected one-shot allow decision, got %+v", dec2)
	}
}

func TestBridgeApprovalScopeMemory(t *testing.T) {
	b := NewBridge()
	key, label, ok := approvalScope(runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"go test ./permission"}`),
	})
	if !ok || key != "bash:go test" || label != "go test" {
		t.Fatalf("unexpected approvalScope: key=%q label=%q ok=%v", key, label, ok)
	}
	b.allowedSession[key] = true

	// Same command class is auto-approved without needing a tea.Program.
	allowed, err := b.Approver().Approve(t.Context(), runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"go test ./..."}`),
	}, "go test requires approval")
	if err != nil || !allowed {
		t.Fatalf("expected auto-approval for remembered scope, got allowed=%v err=%v", allowed, err)
	}

	// A different command class is NOT auto-approved (prog is nil -> returns false).
	allowed, err = b.Approver().Approve(t.Context(), runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"git push origin main"}`),
	}, "git push requires approval")
	if err != nil || allowed {
		t.Fatalf("expected git push not to reuse go test session approval, got allowed=%v err=%v", allowed, err)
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

func TestRunViewFinishCollapsesThinking(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)
	rv.ApplyEvent(runtime.Event{Type: runtime.EventThoughtDelta, Delta: "The user said hello."}, "", th, 80)
	rv.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: "Hello! What can I help you with?"}, "", th, 80)

	live := rv.View(NewApp(Config{}).spin, "", th, 80)
	if !strings.Contains(live, "Hello! What can I help you with?") {
		t.Fatalf("live view should stream the answer, got %q", live)
	}
	if strings.Contains(live, "The user said hello.") {
		t.Fatalf("live view should hide thinking once the answer starts, got %q", live)
	}

	out := rv.Finish(&runtime.RunResult{
		Steps:    1,
		Duration: 900 * time.Millisecond,
		TotalUsage: runtime.Usage{
			InputTokens:     6332,
			CacheReadTokens: 6144,
			OutputTokens:    33,
		},
	}, nil, th, 80)
	if strings.Contains(out, "The user said hello.") {
		t.Fatalf("finished transcript should collapse thinking, got %q", out)
	}
	if !strings.Contains(out, "Thinking") || !strings.Contains(out, "Hello! What can I help you with?") {
		t.Fatalf("finished transcript missing collapsed thinking or answer: %q", out)
	}
	if !strings.Contains(out, "in 6332 (cache 6144) · out 33") {
		t.Fatalf("finished usage line = %q", out)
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
