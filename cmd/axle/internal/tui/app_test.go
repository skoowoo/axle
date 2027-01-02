package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/observe"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool/builtin"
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
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "standard"})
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
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "standard"})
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
	card, _ := app.run.renderApprovalCard("", app.theme, 80)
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
	card2, _ := app.run.renderApprovalCard("", app.theme, 80)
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
	dangerous, key, label, _, _ := resolveApprovalMeta(runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"go test ./permission"}`),
	})
	if dangerous || key != "bash:go test" || label != "go test" {
		t.Fatalf("unexpected resolveApprovalMeta: dangerous=%v key=%q label=%q", dangerous, key, label)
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
	if got := FormatToolSummary("bash", []byte(`{"command":"git status -s"}`), "/repo"); got != "git status -s" {
		t.Fatalf("bash summary = %q", got)
	}
	if got := FormatToolSummary("read", []byte(`{"path":"/repo/llmprovider/presets.go","offset":10,"limit":20}`), "/repo"); got != "llmprovider/presets.go:10-29" {
		t.Fatalf("read summary = %q", got)
	}
	if got := FormatToolSummary("edit", []byte(`{"path":"/repo/llmprovider/router.go"}`), "/repo"); got != "llmprovider/router.go" {
		t.Fatalf("edit summary = %q", got)
	}
}

func TestRunViewFinishCollapsesThinking(t *testing.T) {
	th := DefaultTheme()

	// Calm mode (default): shows answer and clean duration, hides raw thinking & token counts.
	rv := newRunView()
	rv.Start(nil)
	rv.ApplyEvent(runtime.Event{Type: runtime.EventThoughtDelta, Delta: "The user said hello."}, "", th, 80)
	rv.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: "Hello! What can I help you with?"}, "", th, 80)

	live, _ := rv.View(NewApp(Config{}).spin, "", th, 80, 24)
	if !strings.Contains(live, "Hello! What can I help you with?") {
		t.Fatalf("live view should stream the answer, got %q", live)
	}
	if strings.Contains(live, "The user said hello.") {
		t.Fatalf("live view should hide thinking once the answer starts, got %q", live)
	}

	calmOut := ansi.Strip(renderTranscript(rv.Finish(&runtime.RunResult{
		Steps:    1,
		Duration: 900 * time.Millisecond,
		TotalUsage: runtime.Usage{
			InputTokens:     6332,
			CacheReadTokens: 6144,
			OutputTokens:    33,
		},
	}, nil, th, 80), th, 80))
	if !strings.Contains(calmOut, "Hello! What can I help you with?") || !strings.Contains(calmOut, "0.9s") {
		t.Fatalf("calm transcript missing answer or duration: %q", calmOut)
	}
	if strings.Contains(calmOut, "in 6332") || strings.Contains(calmOut, "Thinking") {
		t.Fatalf("calm transcript should hide raw thinking & token metrics, got %q", calmOut)
	}

	// Details mode (Ctrl+O): shows collapsed thinking summary and full token/cache usage.
	rvDetail := newRunView()
	rvDetail.SetDetails(true)
	rvDetail.Start(nil)
	rvDetail.ApplyEvent(runtime.Event{Type: runtime.EventThoughtDelta, Delta: "The user said hello."}, "", th, 80)
	rvDetail.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: "Hello! What can I help you with?"}, "", th, 80)

	out := renderTranscript(rvDetail.Finish(&runtime.RunResult{
		Steps:    1,
		Duration: 900 * time.Millisecond,
		TotalUsage: runtime.Usage{
			InputTokens:     6332,
			CacheReadTokens: 6144,
			OutputTokens:    33,
		},
	}, nil, th, 80), th, 80)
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
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "standard"})
	v1 := app.View()
	if v1.Cursor == nil {
		t.Fatalf("expected hardware cursor to be set for IME anchoring")
	}
	if !v1.AltScreen {
		t.Fatal("expected fullscreen alt screen")
	}
	if v1.Cursor.Position.X < 4 || v1.Cursor.Position.Y < 1 {
		t.Fatalf("unexpected welcome-state cursor pos: %+v", v1.Cursor.Position)
	}

	app.hasActivity = true
	v3 := app.View()
	if v3.Cursor == nil || v3.Cursor.Position.X < 4 || v3.Cursor.Position.Y < 1 {
		t.Fatalf("unexpected active-session cursor pos: %+v", v3.Cursor)
	}
}

func TestStripRedundantCDInBashSummary(t *testing.T) {
	got := FormatToolSummary("bash", []byte(`{"command":"cd /repo/proj && git status --short"}`), "/repo/proj")
	if got != "git status --short" {
		t.Fatalf("expected redundant cd stripped, got %q", got)
	}
	gotQuoted := FormatToolSummary("bash", []byte(`{"command":"cd \"/repo/proj\" && go test ./..."}`), "/repo/proj")
	if gotQuoted != "go test ./..." {
		t.Fatalf("expected quoted redundant cd stripped, got %q", gotQuoted)
	}
	other := FormatToolSummary("bash", []byte(`{"command":"cd /other && ls"}`), "/repo/proj")
	if other != "cd /other && ls" {
		t.Fatalf("expected different cd preserved, got %q", other)
	}
}

func TestLoadSkillSummaryAndSlashSkillsPicker(t *testing.T) {
	if got := FormatToolSummary("load_skill", []byte(`{"name":"deploy-app"}`), "/repo"); got != "deploy-app" {
		t.Fatalf("load_skill summary = %q, want deploy-app", got)
	}
	if got := FormatToolSummary("load_skill", []byte(`{"name":"deploy-app","path":"references/checklist.md"}`), "/repo"); got != "deploy-app · references/checklist.md" {
		t.Fatalf("load_skill path summary = %q", got)
	}

	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "standard"})
	// Verify PickerSkill selection prefills composer cleanly.
	cmd := app.applyPickerChoice(PickerSkill, PickerItem{
		ID:      "deploy-app",
		Title:   "deploy-app",
		Payload: skill.Meta{Name: "deploy-app", Description: "Deploy services", Path: "/tmp/deploy-app/SKILL.md"},
	})
	if len(app.transcript) == 0 {
		t.Fatal("expected skill choice to append a transcript hint")
	}
	_ = cmd
	if got := app.composer.Value(); got != "Use the deploy-app skill to " {
		t.Fatalf("composer value = %q, want prefilled skill prompt", got)
	}

	// Verify long picker meta truncates cleanly without overflowing box width.
	p := NewPicker(PickerSkill, "Agent Skills", []PickerItem{
		{ID: "paseo", Title: "paseo", Meta: strings.Repeat("word ", 40)},
	})
	view := p.View(DefaultTheme(), 60)
	if !strings.Contains(view, "…") {
		t.Fatalf("expected long picker meta truncated with ellipsis:\n%s", view)
	}
}

func TestMCPToolSummaryAndSlashMCPCommand(t *testing.T) {
	if got := FormatToolSummary("docs__search", []byte(`{"query":"auth","limit":3}`), "/repo"); got != `limit=3 query="auth"` {
		t.Fatalf("MCP tool summary = %q", got)
	}
	if !isKnownSlashCommand("/mcp") {
		t.Fatal("expected /mcp to be registered as a known slash command")
	}
}

func TestApprovalCardDangerousWrapRejectWithReasonAndPersist(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "standard"})

	// 1. Dangerous command: shows DANGEROUS badge, hides session/always allow, wraps long command, supports [r] reject+reason.
	replyCh := make(chan approvalDecision, 1)
	m, _ := app.Update(approvalReqMsg{
		Call:       runtime.ToolCall{ID: "d1", Name: "bash", Input: []byte(`{"command":"git reset --hard HEAD && echo this-is-a-very-long-command-that-should-wrap-across-lines-without-truncating-the-end-token"}`)},
		Reason:     "destructive git reset (--hard discards uncommitted changes)",
		Dangerous:  true,
		ScopeKey:   "bash:git reset",
		ScopeLabel: "git reset",
		CanPersist: true,
		ReplyCh:    replyCh,
	})
	app = m.(*App)
	card, _ := app.run.renderApprovalCard("", app.theme, 72)
	if !strings.Contains(card, "DANGEROUS") {
		t.Fatalf("expected DANGEROUS badge on dangerous card:\n%s", card)
	}
	if strings.Contains(card, "(session)") || strings.Contains(card, "always") {
		t.Fatalf("dangerous card must not offer session/always allow:\n%s", card)
	}
	if !strings.Contains(card, "end-token") {
		t.Fatalf("long command should wrap instead of truncating end-token:\n%s", card)
	}

	m, _ = app.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	app = m.(*App)
	if !app.run.rejecting {
		t.Fatalf("expected rejecting mode active")
	}
	m, _ = app.Update(tea.KeyPressMsg{Text: "single commit please"})
	app = m.(*App)
	m, cmd := app.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = m.(*App)
	if len(app.transcript) == 0 {
		t.Fatalf("expected audit line in transcript on rejection")
	}
	_ = cmd
	dec := <-replyCh
	if dec.Allowed || dec.RejectReason != "single commit please" {
		t.Fatalf("expected rejection with reason, got %+v", dec)
	}

	// 2. Non-dangerous persistable scope: [p] triggers AllowAlways.
	replyCh2 := make(chan approvalDecision, 1)
	m, _ = app.Update(approvalReqMsg{
		Call:       runtime.ToolCall{ID: "p1", Name: "bash", Input: []byte(`{"command":"go test ./..."}`)},
		Reason:     "mutating command",
		ScopeKey:   "bash:go test",
		ScopeLabel: "go test",
		CanPersist: true,
		ReplyCh:    replyCh2,
	})
	app = m.(*App)
	m, cmd = app.Update(tea.KeyPressMsg{Code: 'p', Text: "p"})
	app = m.(*App)
	if len(app.transcript) == 0 {
		t.Fatalf("expected audit line in transcript on global allow")
	}
	_ = cmd
	dec2 := <-replyCh2
	if !dec2.Allowed || !dec2.AllowAlways {
		t.Fatalf("expected AllowAlways decision, got %+v", dec2)
	}
}

func TestBridgePermissionHooksAndSessionScopes(t *testing.T) {
	b := NewBridge()
	b.BindPermission(PermissionHooks{
		ConfigPath: "/tmp/permissions.json",
	})
	cfgPath, _, _ := b.PermissionSummary()
	if cfgPath != "/tmp/permissions.json" {
		t.Fatalf("ConfigPath = %q, want /tmp/permissions.json", cfgPath)
	}

	b.allowedSession["bash:go build"] = true
	b.allowedSession["bash:go test"] = true
	ok, err := b.Approver().Approve(t.Context(), runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"go build ./... && go test ./..."}`),
	}, "multiple operations require approval")
	if err != nil || !ok {
		t.Fatalf("expected batch auto-approval from session scopes, got ok=%v err=%v", ok, err)
	}

	// Destructive command is never auto-approved even if unrelated scopes exist.
	ok, err = b.Approver().Approve(t.Context(), runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"git reset --hard HEAD"}`),
	}, "destructive git reset")
	if err != nil || ok {
		t.Fatalf("expected destructive git reset NOT auto-approved, got ok=%v err=%v", ok, err)
	}
}

func TestAskUserInteractiveCard(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "standard"})
	replyCh := make(chan builtin.QuestionAnswer, 1)
	m, _ := app.Update(questionReqMsg{
		Req: builtin.QuestionRequest{
			Question:      "How should I commit?",
			Options:       []builtin.QuestionOption{{Label: "Single commit"}, {Label: "Split commits"}},
			AllowFreeform: true,
		},
		ReplyCh: replyCh,
	})
	app = m.(*App)
	if app.run.question == nil {
		t.Fatalf("expected question card active")
	}
	m, cmd := app.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
	app = m.(*App)
	if app.run.question != nil || len(app.transcript) == 0 {
		t.Fatalf("expected question resolved with audit line")
	}
	_ = cmd
	ans := <-replyCh
	if ans.Selected != "Single commit" || ans.Cancelled {
		t.Fatalf("unexpected answer: %+v", ans)
	}
}

func TestRunViewIntermediateNarrationAndReadOnlyGrouping(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)

	rv.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: "Checking staged diff first."}, "/repo", th, 100)
	flushed := rv.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "t1", Name: "bash", Input: []byte(`{"command":"git status --short"}`), ReadOnly: true},
	}, "/repo", th, 100)
	if !strings.Contains(renderTranscript(flushed, th, 100), "Checking staged diff first.") {
		t.Fatalf("expected intermediate narration flushed on tool start, got %q", renderTranscript(flushed, th, 100))
	}

	if out := rv.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 15,
		ToolResult: &runtime.ToolResult{ToolCallID: "t1", Name: "bash", Content: "M a.go"},
	}, "/repo", th, 100); len(out) != 0 {
		t.Fatalf("expected read-only tool buffered, got %q", renderTranscript(out, th, 100))
	}

	rv.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "t2", Name: "read", Input: []byte(`{"path":"/repo/main.go"}`), ReadOnly: true},
	}, "/repo", th, 100)
	if out := rv.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 10,
		ToolResult: &runtime.ToolResult{ToolCallID: "t2", Name: "read", Content: "package main"},
	}, "/repo", th, 100); len(out) != 0 {
		t.Fatalf("expected second read-only tool buffered, got %q", renderTranscript(out, th, 100))
	}

	summary := ansi.Strip(renderTranscript(rv.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "t3", Name: "bash", Input: []byte(`{"command":"git commit -m hi"}`)},
	}, "/repo", th, 100), th, 100))
	if !strings.Contains(summary, "Reviewed 2 items") {
		t.Fatalf("expected calm grouped read-only summary, got %q", summary)
	}

	// Details mode includes exact explored count and millisecond timing.
	rvDetail := newRunView()
	rvDetail.SetDetails(true)
	rvDetail.Start(nil)
	rvDetail.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "d1", Name: "bash", Input: []byte(`{"command":"git status --short"}`), ReadOnly: true},
	}, "/repo", th, 100)
	rvDetail.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 15,
		ToolResult: &runtime.ToolResult{ToolCallID: "d1", Name: "bash", Content: "M a.go"},
	}, "/repo", th, 100)
	rvDetail.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "d2", Name: "read", Input: []byte(`{"path":"/repo/main.go"}`), ReadOnly: true},
	}, "/repo", th, 100)
	rvDetail.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 10,
		ToolResult: &runtime.ToolResult{ToolCallID: "d2", Name: "read", Content: "package main"},
	}, "/repo", th, 100)
	detailSummary := ansi.Strip(renderTranscript(rvDetail.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "d3", Name: "bash", Input: []byte(`{"command":"git commit -m hi"}`)},
	}, "/repo", th, 100), th, 100))
	if !strings.Contains(detailSummary, "explored 2 items") || !strings.Contains(detailSummary, "25ms") {
		t.Fatalf("expected detailed grouped read-only summary, got %q", detailSummary)
	}
}

func TestComposerStaysVisibleForMidRunSteer(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "standard"})
	app.run.Start(nil)
	app.composer.SetPlaceholder("Type to steer mid-run… (Enter sends immediately)")

	v := app.View()
	if v.Cursor == nil {
		t.Fatalf("expected composer cursor active while running for mid-run steering")
	}
	if !strings.Contains(ansi.Strip(v.Content), "Type to steer mid-run") {
		t.Fatalf("expected steering placeholder in live view:\n%s", v.Content)
	}

	// Slash commands (other than mid-run read-only commands) should be blocked mid-run rather than sent as steer.
	app.composer.ta.SetValue("/session-new")
	m, cmd := app.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = m.(*App)
	if len(app.transcript) == 0 {
		t.Fatalf("expected warning in transcript when running /session-new mid-run")
	}
	_ = cmd
}

func TestConcurrentQuestionAndApprovalQueue(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "standard"})

	q1Ch := make(chan builtin.QuestionAnswer, 1)
	q2Ch := make(chan builtin.QuestionAnswer, 1)
	m, _ := app.Update(questionReqMsg{
		Req:     builtin.QuestionRequest{Question: "Q1?", Options: []builtin.QuestionOption{{Label: "A"}}},
		ReplyCh: q1Ch,
	})
	app = m.(*App)
	m, _ = app.Update(questionReqMsg{
		Req:     builtin.QuestionRequest{Question: "Q2?", Options: []builtin.QuestionOption{{Label: "B"}}},
		ReplyCh: q2Ch,
	})
	app = m.(*App)
	if app.run.question == nil || app.run.question.Req.Question != "Q1?" || len(app.run.questionQueue) != 1 {
		t.Fatalf("expected Q1 active and Q2 queued")
	}
	// Resolve Q1 -> Q2 automatically becomes active.
	m, _ = app.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
	app = m.(*App)
	if got := <-q1Ch; got.Selected != "A" {
		t.Fatalf("expected Q1=A, got %+v", got)
	}
	if app.run.question == nil || app.run.question.Req.Question != "Q2?" {
		t.Fatalf("expected Q2 promoted after Q1 resolved")
	}
	m, _ = app.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
	app = m.(*App)
	if got := <-q2Ch; got.Selected != "B" {
		t.Fatalf("expected Q2=B, got %+v", got)
	}
	if app.run.question != nil {
		t.Fatalf("expected question queue drained")
	}
}

func TestCompactBashLabel(t *testing.T) {
	if got := CompactBashLabel("git status --short && echo --- && git log"); got != "git status --short" {
		t.Fatalf("CompactBashLabel = %q", got)
	}
	// Truncation mid-quote should not leave unbalanced quote/escape residue.
	cleaned := CompactBashLabel(`grep -rn "Mode()\|DefaultEngine" agsh/`)
	if strings.Count(cleaned, `"`)%2 != 0 || strings.HasSuffix(cleaned, `\`) {
		t.Fatalf("unclean truncated label: %q", cleaned)
	}
}

func TestStructuredApprovalInfoAvoidsDisplayReparse(t *testing.T) {
	// Even if a commit message contains `; rm x` or `$5`, typed Approval metadata from
	// permission.NewShellHooks keeps dangerous=false and preserves the git commit scope
	// without re-parsing display text.
	dangerous, scopeKey, scopeLabel, allKeys, _ := resolveApprovalMeta(runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"git commit -m \"fix $5; rm x\""}`),
		Approval: &runtime.ApprovalInfo{
			Dangerous: false,
			Scopes: []runtime.ApprovalScope{{
				Key:   "bash:git commit",
				Label: "git commit",
			}},
		},
	})
	if dangerous || scopeKey != "bash:git commit" || scopeLabel != "git commit" || len(allKeys) != 1 {
		t.Fatalf("typed ApprovalInfo not honored: dangerous=%v key=%q label=%q keys=%v", dangerous, scopeKey, scopeLabel, allKeys)
	}
}

func TestExploringStatusSingularAndNoTrailingSeparator(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)
	rv.statusText = ""
	rv.ro.Add("  ✓ Read a.go", "a.go", 10)
	liveRaw, _ := rv.View(NewApp(Config{}).spin, "", th, 80, 24)
	live := ansi.Strip(liveRaw)
	if !strings.Contains(live, "Reviewing workspace… (1 item)") {
		t.Fatalf("unexpected calm reviewing status line: %q", live)
	}

	rv.SetDetails(true)
	detailRaw, _ := rv.View(NewApp(Config{}).spin, "", th, 80, 24)
	detail := ansi.Strip(detailRaw)
	if !strings.Contains(detail, "1 read-only op)") || strings.Contains(detail, "· )") {
		t.Fatalf("unexpected details Exploring status line: %q", detail)
	}
}

func TestIsKnownSlashCommandAllowsPathsAsSteer(t *testing.T) {
	if !isKnownSlashCommand("/session-new") || !isKnownSlashCommand("/help") || !isKnownSlashCommand("/permission-rules") {
		t.Fatalf("expected built-in slash commands recognized")
	}
	if isKnownSlashCommand("/Users/demo/foo.go") {
		t.Fatalf("file path starting with / must not be treated as a slash command")
	}
}

func TestCancelledAskUserDoesNotDuplicateErrorLine(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)
	rv.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "q1", Name: "ask_user", Input: []byte(`{"question":"Proceed?"}`)},
	}, "/repo", th, 80)
	out := rv.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 5,
		ToolResult: &runtime.ToolResult{
			ToolCallID: "q1",
			Name:       "ask_user",
			Content:    "User cancelled the question without selecting an option. Stop and wait for further instruction.",
			IsError:    true,
		},
	}, "/repo", th, 80)
	if len(out) != 0 {
		t.Fatalf("expected cancelled ask_user tool end to suppress duplicate error line, got %q", renderTranscript(out, th, 80))
	}
}

type noopProvider struct{}

func (noopProvider) ID() string { return "noop" }
func (noopProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	return nil, nil
}
func (noopProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) { return nil, nil }

func TestModelsLoadedSyncsActiveAgentContextWindow(t *testing.T) {
	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: noopProvider{}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: store.NewMemoryStore()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	ag.SetContextWindow(200_000)
	app := NewApp(Config{
		Harness: ag,
		Model:   "compat/deepseek-flash",
	})
	app.Update(modelsLoadedMsg{
		Models: []runtime.ModelInfo{
			{ID: "compat/deepseek-flash", ContextWindow: 1_000_000},
		},
	})
	if got := ag.ContextWindow(); got != 1_000_000 {
		t.Fatalf("Agent.ContextWindow() = %d, want 1000000 after modelsLoadedMsg", got)
	}
}

func TestStreamingHeightClampAndCodeBlockWrap(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)

	var sb strings.Builder
	for i := 1; i <= 40; i++ {
		sb.WriteString("line content\n")
	}
	rv.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: sb.String()}, "", th, 80)

	live, _ := rv.View(NewApp(Config{}).spin, "", th, 80, 18)
	lines := strings.Split(live, "\n")
	if len(lines) > 10 {
		t.Fatalf("expected live streaming view clamped to <= 10 lines for height=18, got %d", len(lines))
	}
	if !strings.Contains(ansi.Strip(live), "streaming ·") {
		t.Fatalf("expected streaming overflow header, got:\n%s", live)
	}

	// Code blocks must wrap instead of truncating trailing tokens.
	md := "```go\nconst longIdentifier = \"prefix-middle-end-sentinel-token-1234567890\"\n```"
	rendered := ansi.Strip(RenderMarkdown(md, th, 44))
	if !strings.Contains(rendered, "1234567890") {
		t.Fatalf("expected code block to wrap without losing tail token, got:\n%s", rendered)
	}
}

func TestHardwareCursorOnRejectAndQuestionCustomInput(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "standard"})

	// Approval rejection mode sets hardware cursor and supports Backspace.
	m, _ := app.Update(approvalReqMsg{
		Call:    runtime.ToolCall{ID: "a1", Name: "bash", Input: []byte(`{"command":"rm -rf build"}`)},
		Reason:  "destructive",
		ReplyCh: make(chan approvalDecision, 1),
	})
	app = m.(*App)
	m, _ = app.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	app = m.(*App)
	m, _ = app.Update(tea.KeyPressMsg{Text: "no"})
	app = m.(*App)
	v := app.View()
	if v.Cursor == nil {
		t.Fatal("expected hardware cursor in approval reject reason mode")
	}
	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	app = m.(*App)
	if app.run.rejectBuf != "n" {
		t.Fatalf("expected Backspace to edit rejectBuf, got %q", app.run.rejectBuf)
	}

	// Freeform ask_user mode sets hardware cursor and supports Backspace.
	app2 := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "standard"})
	m, _ = app2.Update(questionReqMsg{
		Req:     builtin.QuestionRequest{Question: "Branch name?", AllowFreeform: true},
		ReplyCh: make(chan builtin.QuestionAnswer, 1),
	})
	app2 = m.(*App)
	m, _ = app2.Update(tea.KeyPressMsg{Text: "ux"})
	app2 = m.(*App)
	if app2.View().Cursor == nil {
		t.Fatal("expected hardware cursor in ask_user freeform mode")
	}
	m, _ = app2.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	app2 = m.(*App)
	if app2.run.qCustomBuf != "u" {
		t.Fatalf("expected Backspace to edit qCustomBuf, got %q", app2.run.qCustomBuf)
	}
}

func TestStatusBarWidthAndUsageLifecycle(t *testing.T) {
	app := NewApp(Config{Model: "anthropic/claude-sonnet-4-5-20250929", Reasoning: runtime.ReasoningHigh})
	app.width = 64

	// Live EventUsage updates status bar immediately.
	m, _ := app.Update(agentEventMsg{Event: runtime.Event{
		Type:  runtime.EventUsage,
		Usage: &runtime.Usage{InputTokens: 10000, CacheReadTokens: 8000},
	}})
	app = m.(*App)
	if app.lastInputTokens != 10000 || app.lastCacheRead != 8000 {
		t.Fatalf("unexpected live usage state: in=%d cache=%d", app.lastInputTokens, app.lastCacheRead)
	}
	bar := ansi.Strip(app.statusBar())
	if ansi.StringWidth(bar) > app.width {
		t.Fatalf("statusBar overflowed terminal width (%d > %d): %q", ansi.StringWidth(bar), app.width, bar)
	}

	// /session-new resets all usage counters including cache read.
	app.handleSlash("/session-new")
	if app.lastInputTokens != 0 || app.lastCacheRead != 0 || app.lastTotalIn != 0 {
		t.Fatalf("expected /session-new to reset usage counters, got in=%d cache=%d total=%d", app.lastInputTokens, app.lastCacheRead, app.lastTotalIn)
	}

	// Restoring history recovers lastInputTokens.
	m, _ = app.Update(historyLoadedMsg{Records: []runtime.Record{
		{Kind: runtime.RecordMessage, Message: &runtime.Message{Role: runtime.RoleAssistant, Usage: &runtime.Usage{InputTokens: 4200, CacheReadTokens: 800}}},
	}})
	app = m.(*App)
	if app.lastInputTokens != 4200 {
		t.Fatalf("expected historyLoadedMsg to restore lastInputTokens=4200, got %d", app.lastInputTokens)
	}

	// Cancelled run prints gentle stopped note instead of red error.
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)
	out := ansi.Strip(renderTranscript(rv.Finish(nil, context.Canceled, th, 80), th, 80))
	if !strings.Contains(out, "stopped") || strings.Contains(out, "context canceled") {
		t.Fatalf("expected gentle stopped notice on Ctrl+C cancel, got %q", out)
	}

	// Default reasoning is medium.
	defaultApp := NewApp(Config{Model: "anthropic/claude-sonnet-4-5-20250929"})
	if defaultApp.cfg.Reasoning != runtime.ReasoningMedium {
		t.Fatalf("expected default reasoning=medium, got %q", defaultApp.cfg.Reasoning)
	}

	// /reasoning rejects invalid effort values (including legacy names) and accepts normalized levels.
	for _, bad := range []string{"turbo", "default", "off", "minimal", "xhigh"} {
		app.handleSlash("/reasoning " + bad)
		if app.cfg.Reasoning != runtime.ReasoningHigh {
			t.Fatalf("invalid reasoning level %q should not overwrite current value, got %q", bad, app.cfg.Reasoning)
		}
	}
	app.handleSlash("/reasoning none")
	if app.cfg.Reasoning != runtime.ReasoningNone {
		t.Fatalf("expected /reasoning none to set reasoning=none, got %q", app.cfg.Reasoning)
	}
}

func TestShortenHomeRespectsPathBoundary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := ShortenHome(home); got != "~" {
		t.Fatalf("ShortenHome(home) = %q, want ~", got)
	}
	if got := ShortenHome(home + "/proj"); got != "~/proj" {
		t.Fatalf("ShortenHome(home/proj) = %q, want ~/proj", got)
	}
	sibling := home + "extra/proj"
	if got := ShortenHome(sibling); strings.HasPrefix(got, "~") {
		t.Fatalf("ShortenHome must not match sibling prefix %q -> %q", sibling, got)
	}
}

type replyStream struct {
	sent bool
}

func (s *replyStream) Next() (runtime.ModelEvent, error) {
	if s.sent {
		return runtime.ModelEvent{}, io.EOF
	}
	s.sent = true
	return runtime.ModelEvent{Type: runtime.ModelEventTextDelta, Delta: "Final assistant answer."}, nil
}
func (s *replyStream) Close() error { return nil }

func TestSlashContextInspectAndDump(t *testing.T) {
	rec := observe.NewContextRecorder()
	wrapped := rec.Middleware()(runtime.ModelFunc(func(context.Context, runtime.ModelRequest) (runtime.ModelResponse, error) {
		return runtime.ModelResponse{
			Message:    runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("Final assistant answer.")}},
			StopReason: runtime.StopEndTurn,
		}, nil
	}))
	if _, err := wrapped.Generate(context.Background(), runtime.ModelRequest{
		SessionID: "sess-ctx-test",
		Model:     "deepseek/deepseek-flash",
		System:    runtime.SystemPrompt{StaticPrefix: "Static rules."},
		Tools:     []runtime.ToolSpec{{Name: "read", Description: "Read file", ReadOnly: true}},
		Messages:  []runtime.Message{{Role: runtime.RoleUser, Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")}}},
	}); err != nil {
		t.Fatal(err)
	}

	app := NewApp(Config{
		Model:           "deepseek/deepseek-flash",
		ContextRecorder: rec,
	})
	app.handleSlash("/context-inspect")
	if len(app.transcript) == 0 {
		t.Fatal("expected /context-inspect to append transcript")
	}

	outFile := filepath.Join(t.TempDir(), "dump.md")
	app.handleSlash("/context-dump " + outFile)
	if len(app.transcript) < 2 {
		t.Fatal("expected /context-dump to append transcript")
	}
	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read dumped context: %v", err)
	}
	for _, want := range []string{"Static rules.", "deepseek/deepseek-flash", "── RESPONSE (assistant) ──", "Final assistant answer."} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("unexpected dumped context missing %q:\n%s", want, string(data))
		}
	}

	// /session-new resets recorded context.
	app.handleSlash("/session-new")
	if _, _, _, ok := rec.Last(); ok {
		t.Fatal("expected /session-new to reset ContextRecorder")
	}
	if rec.LastResponse() != nil {
		t.Fatal("expected /session-new to reset LastResponse")
	}
}

func TestPermissionModeShiftTabAndSlashCommand(t *testing.T) {
	var modes []permission.Mode
	app := NewApp(Config{
		Model:          "deepseek/deepseek-flash",
		PermissionMode: "standard",
		OnPermissionModeChange: func(m permission.Mode) error {
			modes = append(modes, m)
			return nil
		},
	})

	// Shift+Tab cycles standard -> readonly -> supervised -> standard (never permissive).
	for _, want := range []permission.Mode{permission.ModeReadOnly, permission.ModeSupervised, permission.ModeStandard} {
		m, _ := app.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
		app = m.(*App)
		if app.cfg.PermissionMode != string(want) {
			t.Fatalf("after Shift+Tab permission mode = %q, want %q", app.cfg.PermissionMode, want)
		}
	}
	if len(modes) != 3 {
		t.Fatalf("expected 3 permission mode callbacks, got %v", modes)
	}

	// /permission-mode permissive switches explicitly; subsequent Shift+Tab steps down to standard.
	app.handleSlash("/permission-mode permissive")
	if app.cfg.PermissionMode != string(permission.ModePermissive) {
		t.Fatalf("expected permissive mode, got %q", app.cfg.PermissionMode)
	}
	m, _ := app.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	app = m.(*App)
	if app.cfg.PermissionMode != string(permission.ModeStandard) {
		t.Fatalf("Shift+Tab from permissive should step back to standard, got %q", app.cfg.PermissionMode)
	}

	// /permission-mode with no args opens Permission Mode Picker with all 4 modes.
	app.handleSlash("/permission-mode")
	if app.picker == nil || app.picker.Kind != PickerPermissionMode || len(app.picker.Items) != 4 {
		t.Fatalf("expected PickerPermissionMode with 4 items, got %+v", app.picker)
	}
}

func TestCtrlODetailsToggleAndStatusBar(t *testing.T) {
	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: noopProvider{}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: store.NewMemoryStore()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	ag.SetContextWindow(100_000)
	app := NewApp(Config{
		Harness:        ag,
		Model:          "deepseek/deepseek-flash",
		PermissionMode: "readonly",
		Reasoning:      runtime.ReasoningHigh,
	})
	app.width = 110

	// Default calm status bar: shows permission badge, model, and non-default reasoning; hides ctx 0.
	calmBar := ansi.Strip(app.statusBar())
	if !strings.Contains(calmBar, "Read-only") || !strings.Contains(calmBar, "deepseek-flash") || !strings.Contains(calmBar, "reasoning:high") {
		t.Fatalf("calm status bar missing permission mode, model, or non-default reasoning: %q", calmBar)
	}
	if strings.Contains(calmBar, "ctx ") {
		t.Fatalf("calm status bar should hide low-value ctx 0 telemetry: %q", calmBar)
	}

	// Default medium reasoning stays hidden in calm mode.
	app.cfg.Reasoning = runtime.ReasoningMedium
	if strings.Contains(ansi.Strip(app.statusBar()), "reasoning:") {
		t.Fatalf("calm status bar should hide default medium reasoning: %q", ansi.Strip(app.statusBar()))
	}
	app.cfg.Reasoning = runtime.ReasoningHigh

	// High context usage (>=70%) surfaces a warning even in calm mode.
	app.lastInputTokens = 75_000
	warnBar := ansi.Strip(app.statusBar())
	if !strings.Contains(warnBar, "ctx 75%") {
		t.Fatalf("expected high-context warning in calm status bar: %q", warnBar)
	}

	// Ctrl+O enables details mode with full token/cache/reasoning telemetry.
	app.lastTotalIn = 75_000
	app.lastCacheRead = 60_000
	m, _ := app.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	app = m.(*App)
	if !app.details || !app.run.details {
		t.Fatalf("expected Ctrl+O to enable details mode")
	}
	detailBar := ansi.Strip(app.statusBar())
	if !strings.Contains(detailBar, "ctx 75.0k/100.0k") || !strings.Contains(detailBar, "cache 80%") || !strings.Contains(detailBar, "reasoning:high") {
		t.Fatalf("details status bar missing telemetry: %q", detailBar)
	}
}

func TestHumanToolActivityAndApprovalHeadlines(t *testing.T) {
	active, done := humanToolActivity("read", "Q4-report.md")
	if active != "Reading Q4-report.md" || done != "Read Q4-report.md" {
		t.Fatalf("read activity = (%q, %q)", active, done)
	}
	active, done = humanToolActivity("bash", "python3 analyze.py data.csv")
	if active != "Processing data" || done != "Processed data" {
		t.Fatalf("python bash activity = (%q, %q)", active, done)
	}
	active, done = humanToolActivity("notion__search", `query="roadmap"`)
	if active != "Using notion: search" || done != "Used notion: search" {
		t.Fatalf("mcp activity = (%q, %q)", active, done)
	}

	if got := humanApprovalHeadline("write", "summary.md"); got != "Create or overwrite file?" {
		t.Fatalf("write headline = %q", got)
	}
	if got := humanApprovalHeadline("bash", "mv a.pdf archive/"); got != "Move or rename files?" {
		t.Fatalf("mv headline = %q", got)
	}
	if got := humanApprovalHeadline("bash", "curl https://example.com"); got != "Access external network?" {
		t.Fatalf("curl headline = %q", got)
	}
	if got := humanApprovalHeadline("gmail__send", ""); got != "Run gmail tool (send)?" {
		t.Fatalf("mcp headline = %q", got)
	}
}

func TestSlashMenuFitsTerminalHeightAndHidesWelcomeCard(t *testing.T) {
	app := NewApp(Config{
		Model:          "deepseek/deepseek-flash",
		PermissionMode: "standard",
	})
	app.width = 80
	app.height = 24

	m, _ := app.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	app = m.(*App)
	view := ansi.Strip(app.View().Content)
	lines := strings.Split(view, "\n")
	if len(lines) != app.height {
		t.Fatalf("fullscreen frame should fill 24 rows, got %d:\n%s", len(lines), view)
	}
	if strings.Contains(view, "AI Workbench") {
		t.Fatalf("Welcome Card should yield while slash menu is open:\n%s", view)
	}
	for _, want := range []string{"/model", "/reasoning", "/permission-mode", "/session-new", "/session-resume"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q visible at top of slash menu:\n%s", want, view)
		}
	}

	// Resource-prefix filter: /session reveals all 5 session commands grouped together.
	app.composer.SetValue("/session")
	sessionMatches := app.composer.matchingSlash()
	if len(sessionMatches) != 5 {
		t.Fatalf("expected 5 /session-* matches, got %+v", sessionMatches)
	}
	// Substring filter: /dump finds /context-dump and /mode finds /permission-mode.
	app.composer.SetValue("/dump")
	dumpMatches := app.composer.matchingSlash()
	if len(dumpMatches) != 1 || dumpMatches[0].Name != "/context-dump" {
		t.Fatalf("expected /dump to match /context-dump, got %+v", dumpMatches)
	}
	app.composer.SetValue("/mode")
	modeMatches := app.composer.matchingSlash()
	if len(modeMatches) < 2 || modeMatches[0].Name != "/model" || modeMatches[1].Name != "/permission-mode" {
		t.Fatalf("expected /mode prefix /model first then substring /permission-mode, got %+v", modeMatches)
	}
}

func TestSlashAndPickerScrollStabilityAndShiftTabInMenu(t *testing.T) {
	app := NewApp(Config{
		Model:          "deepseek/deepseek-flash",
		PermissionMode: "standard",
	})
	app.width = 80
	app.height = 18 // maxRows = 10 (< 17 slash commands)

	m, _ := app.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	app = m.(*App)
	_ = app.View()

	// Scroll down past the viewport so slashScroll advances to 2.
	for i := 0; i < 11; i++ {
		m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		app = m.(*App)
		_ = app.View()
	}
	scrollAt11 := app.composer.slashScroll
	if scrollAt11 != 2 {
		t.Fatalf("expected slashScroll=2 at cursor 11, got %d", scrollAt11)
	}

	// Stepping Up once must keep viewport steady (scroll stays 2, does not snap back to 0!).
	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	app = m.(*App)
	_ = app.View()
	if app.composer.slashScroll != 2 {
		t.Fatalf("expected stable slashScroll=2 when moving up inside viewport, got %d", app.composer.slashScroll)
	}

	// Shift+Tab inside slash menu moves selection up instead of mutating permission mode.
	prevCursor := app.composer.slashCursor
	m, _ = app.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	app = m.(*App)
	if app.cfg.PermissionMode != "standard" {
		t.Fatalf("Shift+Tab inside slash menu should not change permission mode, got %q", app.cfg.PermissionMode)
	}
	if app.composer.slashCursor != prevCursor-1 {
		t.Fatalf("Shift+Tab inside slash menu should move cursor up: got %d, want %d", app.composer.slashCursor, prevCursor-1)
	}

	// Same scroll stability in Picker.
	items := make([]PickerItem, 15)
	for i := range items {
		items[i] = PickerItem{ID: string(rune('a' + i)), Title: "item-" + string(rune('a'+i))}
	}
	p := NewPicker(PickerModel, "Models", items)
	for i := 0; i < 11; i++ {
		p.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		_ = p.View(DefaultTheme(), 80, 18) // maxRows = 10
	}
	if p.Scroll != 2 {
		t.Fatalf("expected Picker.Scroll=2 at cursor 11, got %d", p.Scroll)
	}
	p.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	_ = p.View(DefaultTheme(), 80, 18)
	if p.Scroll != 2 {
		t.Fatalf("expected stable Picker.Scroll=2 when moving up inside viewport, got %d", p.Scroll)
	}
}

func TestRunViewAntiJitterHeightAndWidthInvariants(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)

	// 1. Calm-mode parallel tools stay locked to exactly 1 physical line within terminal width.
	for i := 1; i <= 5; i++ {
		id := string(rune('a' + i))
		rv.ApplyEvent(runtime.Event{
			Type: runtime.EventToolStart,
			ToolCall: &runtime.ToolCall{
				ID:       id,
				Name:     "read",
				Input:    []byte(`{"path":"/very/long/path/to/some/quarterly-financial-analysis-document-2026.md"}`),
				ReadOnly: true,
			},
		}, "", th, 64)
		live, _ := rv.View(NewApp(Config{}).spin, "", th, 64, 24)
		lines := strings.Split(live, "\n")
		if len(lines) != 1 {
			t.Fatalf("calm parallel tools (%d active) should stay locked to 1 line, got %d:\n%s", i, len(lines), live)
		}
		if w := ansi.StringWidth(lines[0]); w > 63 {
			t.Fatalf("active tool line exceeded terminal width (%d > 63): %q", w, ansi.Strip(lines[0]))
		}
	}

	// 2. Long unwrapped streaming paragraph is visually wrapped and clamped to terminal height.
	rv2 := newRunView()
	rv2.Start(nil)
	longParagraph := strings.Repeat("word ", 300) // single logical line, > 20 visual rows at width=60
	rv2.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: longParagraph}, "", th, 60)
	live, _ := rv2.View(NewApp(Config{}).spin, "", th, 60, 18)
	lines := strings.Split(live, "\n")
	if len(lines) > 10 {
		t.Fatalf("wrapped streaming paragraph should clamp to <= 10 rows at height=18, got %d", len(lines))
	}
	for i, ln := range lines {
		if w := ansi.StringWidth(ln); w > 59 {
			t.Fatalf("streaming line %d exceeded terminal width (%d > 59): %q", i, w, ansi.Strip(ln))
		}
	}

	// 3. Spinner does not stay active when idle or while streaming text.
	if rv2.NeedsSpinner() {
		t.Fatal("NeedsSpinner should be false while streaming text")
	}
	app := NewApp(Config{Model: "deepseek/deepseek-flash"})
	if app.run.NeedsSpinner() {
		t.Fatal("NeedsSpinner should be false while idle")
	}
	_, cmd := app.Update(app.spin.Tick())
	if cmd != nil {
		t.Fatal("idle spinner tick should not reschedule itself")
	}
}

func TestPrintedTranscriptLinesFitTerminalWidth(t *testing.T) {
	th := DefaultTheme()
	cjk := "这个改动量很大（160 个文件，重构级别）。我先查看整体架构和设计文档，再分层细看。"
	mixed := "核心 runtime 只有 ~2000 行，我先自己读。同时并行派子代理去审各子系统。子代理会分别检查 SDK facade、session store、tool runner 和 ACP。"
	earlyWrap := strings.Repeat("a", 39) + "界" + strings.Repeat("a", 39)

	for _, width := range []int{40, 67, 80, 100} {
		limit := contentWidth(width)
		md := RenderMarkdown(cjk+"\n"+mixed, th, width)
		for i, line := range strings.Split(md, "\n") {
			if w := ansi.StringWidth(line); w > limit {
				t.Fatalf("markdown line %d exceeded content width %d (%d): %q", i, limit, w, ansi.Strip(line))
			}
		}

		fitted := fitPrintBlock(cjk+"\n"+mixed+"\n"+earlyWrap, width)
		if fitted == "" {
			t.Fatal("expected wrapped print block")
		}
		for i, line := range strings.Split(fitted, "\n") {
			if w := ansi.StringWidth(line); w > limit {
				t.Fatalf("printed line %d exceeded content width %d (%d): %q", i, limit, w, ansi.Strip(line))
			}
		}
		if width == 40 && strings.Contains(fitted, earlyWrap) {
			t.Fatalf("early-wrap CJK line should be split before println, got %q", fitted)
		}
		if fitPrintBlock(md, width) != md {
			t.Fatalf("fitted markdown was recut at width %d", width)
		}
	}

	app := NewApp(Config{Model: "deepseek/deepseek-v4.1-flash", PermissionMode: "standard"})
	app.width = 80
	app.hasActivity = true
	app.run.Start(nil)
	app.composer.SetRunning(true)
	app.composer.SetPlaceholder("Type to steer mid-run… (Enter sends immediately)")
	view := app.View().Content
	for i, line := range strings.Split(view, "\n") {
		if w := ansi.StringWidth(line); w > contentWidth(app.width) {
			t.Fatalf("live view line %d exceeded content width (%d): %q", i, w, ansi.Strip(line))
		}
	}
}

func TestMarkdownFitsOnceWithHangingIndent(t *testing.T) {
	th := DefaultTheme()
	list := "- 很长的条目：同时并行派子代理去审各子系统，子代理会分别检查 SDK facade、session store、tool runner 和 ACP 协议边界。"
	prose := "核心 runtime 只有 ~2000 行，我先自己读。同时并行派子代理去审各子系统。子代理会分别检查 SDK facade、session store、tool runner 和 ACP。"
	body := prose + "\n" + list

	for _, width := range []int{28, 40, 80} {
		rendered := RenderMarkdown(body, th, width)
		limit := contentWidth(width)
		plain := ansi.Strip(rendered)
		for i, line := range strings.Split(plain, "\n") {
			if strings.TrimSpace(line) == "•" {
				t.Fatalf("width %d split a list marker onto its own line:\n%s", width, plain)
			}
			if w := ansi.StringWidth(line); w > limit {
				t.Fatalf("width %d line %d is %d cells:\n%s", width, i, w, plain)
			}
		}

		rv := newRunView()
		rv.Start(nil)
		rv.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: body}, "", th, width)
		live, _ := rv.View(NewApp(Config{}).spin, "", th, width, 40)
		if ansi.Strip(live) != plain {
			t.Fatalf("streaming view rewrapped markdown at width %d:\nmarkdown:\n%s\nlive:\n%s", width, plain, ansi.Strip(live))
		}
	}

	listPlain := ansi.Strip(RenderMarkdown(list, th, 40))
	lines := strings.Split(listPlain, "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "• ") {
		t.Fatalf("expected a wrapped list, got:\n%s", listPlain)
	}
	for _, line := range lines[1:] {
		if !strings.HasPrefix(line, "  ") {
			t.Fatalf("list continuation lost hanging indent:\n%s", listPlain)
		}
	}

	code := ansi.Strip(RenderMarkdown("```go\nconst longIdentifier = \"prefix-middle-end-sentinel-token-1234567890\"\n```", th, 28))
	for _, line := range strings.Split(code, "\n") {
		if ansi.StringWidth(line) > contentWidth(28) {
			t.Fatalf("code box exceeded content width at 28 columns:\n%s", code)
		}
		if strings.HasPrefix(line, "───") || strings.HasPrefix(line, "───╮") || strings.HasPrefix(line, "───╯") {
			t.Fatalf("code box border was split:\n%s", code)
		}
	}
	if !strings.Contains(code, "1234567890") {
		t.Fatalf("narrow code block dropped the tail token:\n%s", code)
	}

	path := ansi.Strip(fitPrintBlock("  path: /Users/skoowu/hardhacker/axle/cmd/axle/internal/tui/format.go", 40))
	pathLines := strings.Split(path, "\n")
	if len(pathLines) < 2 {
		t.Fatalf("expected the path to wrap, got %q", path)
	}
	for _, line := range pathLines[1:] {
		if !strings.HasPrefix(line, "  ") {
			t.Fatalf("path continuation lost its indent:\n%s", path)
		}
	}
	if strings.Contains(path, "i\nnternal") || strings.Contains(path, "i\nternal") {
		t.Fatalf("path broke inside a segment:\n%s", path)
	}
}

func TestLiveViewFitsContentWidth(t *testing.T) {
	app := NewApp(Config{Model: "deepseek/deepseek-v4.1-flash", PermissionMode: "standard", Cwd: "/Users/skoowu/hardhacker/axle"})
	assertFits := func(label, view string, width, height int) {
		t.Helper()
		limit := contentWidth(width)
		lines := strings.Split(view, "\n")
		if height > 0 && len(lines) != height {
			t.Fatalf("%s width %d frame rows=%d, want %d", label, width, len(lines), height)
		}
		for i, line := range lines {
			if w := ansi.StringWidth(line); w > limit {
				t.Fatalf("%s width %d line %d is %d cells: %q", label, width, i, w, ansi.Strip(line))
			}
		}
	}

	for _, width := range []int{32, 48, 80, 120} {
		app.width = width
		app.height = 24
		app.composer.SetWidth(width)
		app.picker = nil
		app.composer.SetValue("")
		for _, active := range []bool{false, true} {
			app.hasActivity = active
			assertFits(fmt.Sprintf("live active=%v", active), app.View().Content, width, app.height)
		}

		app.hasActivity = false
		app.composer.SetValue("/")
		assertFits("slash", app.View().Content, width, app.height)
		app.composer.SetValue("")

		app.picker = NewPicker(PickerModel, "Select Model", []PickerItem{
			{ID: "deepseek/deepseek-v4.1-flash", Title: "deepseek/deepseek-v4.1-flash", Meta: "default model with a long description", Current: true},
		})
		assertFits("picker", app.View().Content, width, app.height)
		app.picker = nil

		welcome := app.renderWelcomeCard(width)
		for i, line := range strings.Split(welcome, "\n") {
			if w := ansi.StringWidth(line); w > cappedBoxWidth(width, 88) {
				t.Fatalf("welcome width %d line %d is %d cells: %q", width, i, w, ansi.Strip(line))
			}
		}

		setup := newSetupModel(SetupConfig{})
		setup.width = width
		setup.height = 24
		assertFits("setup", setup.View().Content, width, setup.height)
	}
}

func TestWrapAndTruncateRespectNarrowWidth(t *testing.T) {
	for _, width := range []int{1, 4, 8, 16} {
		for _, line := range wrapLines("路径/very-long-segment 和中文内容", width, 6) {
			if w := ansi.StringWidth(line); w > width && width >= 2 {
				t.Fatalf("wrapLines width %d produced %d cells: %q", width, w, line)
			}
		}
		got := truncateDisplay("需要截断的很长说明文字", width)
		if w := ansi.StringWidth(got); w > width {
			t.Fatalf("truncateDisplay width %d produced %d cells: %q", width, w, got)
		}
	}
}

func TestResizeWidthChangeKeepsComposerFitted(t *testing.T) {
	app := NewApp(Config{Model: "deepseek/deepseek-v4.1-flash", PermissionMode: "standard"})
	m, _ := app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	app = m.(*App)

	app.hasActivity = true
	app.appendTranscript(markdownEntry("```go\nfmt.Println(\"hello world from a reasonably long code line\")\n```"))
	if len(app.transcript) != 1 || app.transcript[0].kind != transcriptMarkdown {
		t.Fatalf("transcript = %#v", app.transcript)
	}

	m, _ = app.Update(tea.WindowSizeMsg{Width: 64, Height: 30})
	app = m.(*App)
	if app.width != 64 {
		t.Fatalf("width = %d, want 64", app.width)
	}

	plain := ansi.Strip(app.View().Content)
	limit := contentWidth(app.width)
	var boxLines int
	for i, line := range strings.Split(plain, "\n") {
		if w := ansi.StringWidth(line); w > limit {
			t.Fatalf("resized view line %d exceeded content width %d (%d): %q", i, limit, w, line)
		}
		if strings.Contains(line, "╭") || strings.Contains(line, "╰") || strings.Contains(line, "│") {
			boxLines++
		}
	}
	if boxLines < 3 {
		t.Fatalf("expected composer and code box after resize:\n%s", plain)
	}
	if strings.Contains(plain, "╭──") && strings.Count(plain, "╮") < 2 {
		t.Fatalf("code box border broke after resize:\n%s", plain)
	}

	m, _ = app.Update(tea.WindowSizeMsg{Width: 40, Height: 16})
	app = m.(*App)
	narrow := ansi.Strip(app.View().Content)
	if strings.Count(narrow, "\n")+1 != 16 {
		t.Fatalf("resized frame height = %d, want 16:\n%s", strings.Count(narrow, "\n")+1, narrow)
	}
	for i, line := range strings.Split(narrow, "\n") {
		if w := ansi.StringWidth(line); w > contentWidth(40) {
			t.Fatalf("narrow frame line %d is %d cells: %q", i, w, line)
		}
	}
	if !strings.Contains(narrow, "hello world") {
		t.Fatalf("resized markdown lost code content:\n%s", narrow)
	}

	app.handleSlash("/clear")
	if len(app.transcript) != 0 {
		t.Fatalf("/clear should drop transcript, got %#v", app.transcript)
	}
}

func TestTranscriptScrollAndFollow(t *testing.T) {
	app := NewApp(Config{Model: "deepseek/deepseek-v4.1-flash", PermissionMode: "standard"})
	app.width, app.height = 80, 12
	app.hasActivity = true
	for i := 0; i < 30; i++ {
		app.appendTranscript(plainEntry(fmt.Sprintf("transcript line %02d", i)))
	}
	bottom := ansi.Strip(app.View().Content)
	if !strings.Contains(bottom, "transcript line 29") {
		t.Fatalf("follow mode should show the latest line:\n%s", bottom)
	}
	app.scrollTranscript(-20)
	scrolled := ansi.Strip(app.View().Content)
	if strings.Contains(scrolled, "transcript line 29") {
		t.Fatalf("scroll up should leave the tail:\n%s", scrolled)
	}
	if strings.Contains(scrolled, "transcript line 29") || !strings.Contains(scrolled, "transcript line") {
		t.Fatalf("scroll up should reveal earlier lines:\n%s", scrolled)
	}
}

func TestMarkdownTableRendering(t *testing.T) {
	th := DefaultTheme()
	md := strings.Join([]string{
		"| 模块 | 状态 | 说明 |",
		"| :--- | :---: | ---: |",
		"| runtime | 通过 | 循环保持单向依赖 |",
		"| tui | 需修 | 表格要按终端宽度排版 |",
		"",
		"普通句子里的 a | b 不应被当成表格。",
	}, "\n")

	for _, width := range []int{40, 80} {
		rendered := RenderMarkdown(md, th, width)
		plain := ansi.Strip(rendered)
		limit := contentWidth(width)
		for i, line := range strings.Split(plain, "\n") {
			if w := ansi.StringWidth(line); w > limit {
				t.Fatalf("table line %d exceeded content width %d (%d):\n%s", i, limit, w, plain)
			}
		}
		for _, want := range []string{"┌", "│", "模块", "runtime", "需修", "普通句子里的 a | b"} {
			if !strings.Contains(plain, want) {
				t.Fatalf("width %d missing %q:\n%s", width, want, plain)
			}
		}
		if strings.Contains(plain, "| :---") || strings.Contains(plain, "| 模块 |") {
			t.Fatalf("width %d left raw table syntax:\n%s", width, plain)
		}
		if fitPrintBlock(rendered, width) != rendered {
			t.Fatalf("fitted table was recut at width %d", width)
		}
	}

	escaped := ansi.Strip(RenderMarkdown("| name | note |\n| --- | --- |\n| a\\|b | keep |", th, 40))
	if !strings.Contains(escaped, "a|b") {
		t.Fatalf("escaped pipe was not preserved:\n%s", escaped)
	}

	code := ansi.Strip(RenderMarkdown("```\n| a | b |\n| --- | --- |\n```", th, 40))
	if !strings.Contains(code, "| a | b |") {
		t.Fatalf("table inside a code fence should stay literal:\n%s", code)
	}

	plainTable := ansi.Strip(RenderMarkdown("模块 | 状态\n--- | ---\nruntime | 通过", th, 40))
	if !strings.Contains(plainTable, "┌") || !strings.Contains(plainTable, "runtime") {
		t.Fatalf("table without outer pipes was not rendered:\n%s", plainTable)
	}

	wide := "| a | b | c | d | e | f | g | h |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n| 模块 | 状态 | 说明 | 备注 | 路径 | 结果 | 耗时 | 负责人 |"
	for _, width := range []int{28, 40} {
		rendered := RenderMarkdown(wide, th, width)
		plain := ansi.Strip(rendered)
		limit := contentWidth(width)
		for i, line := range strings.Split(plain, "\n") {
			if w := ansi.StringWidth(line); w > limit {
				t.Fatalf("wide table line %d exceeded content width %d (%d):\n%s", i, limit, w, plain)
			}
		}
		for _, want := range []string{"模块", "状态", "负责人"} {
			if !strings.Contains(plain, want) {
				t.Fatalf("width %d dropped %q from a wide table:\n%s", width, want, plain)
			}
		}
		if fitPrintBlock(rendered, width) != rendered {
			t.Fatalf("wide table was recut at width %d", width)
		}
	}
}
