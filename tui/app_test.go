package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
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
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "ask"})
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
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "ask"})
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
	dangerous, key, label, _, _ := resolveApprovalMeta(runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"go test ./permission"}`),
	}, "mutating command")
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
	rv.ApplyEvent(runtime.Event{Type: runtime.EventThoughtDelta, Delta: "The user said hello."}, "", nil, th, 80)
	rv.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: "Hello! What can I help you with?"}, "", nil, th, 80)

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
	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "ask"})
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

func TestStripRedundantCDInBashSummary(t *testing.T) {
	got := formatToolSummary("bash", []byte(`{"command":"cd /repo/proj && git status --short"}`), "/repo/proj")
	if got != "git status --short" {
		t.Fatalf("expected redundant cd stripped, got %q", got)
	}
	gotQuoted := formatToolSummary("bash", []byte(`{"command":"cd \"/repo/proj\" && go test ./..."}`), "/repo/proj")
	if gotQuoted != "go test ./..." {
		t.Fatalf("expected quoted redundant cd stripped, got %q", gotQuoted)
	}
	other := formatToolSummary("bash", []byte(`{"command":"cd /other && ls"}`), "/repo/proj")
	if other != "cd /other && ls" {
		t.Fatalf("expected different cd preserved, got %q", other)
	}
}

func TestLoadSkillSummaryAndSlashSkillsPicker(t *testing.T) {
	if got := formatToolSummary("load_skill", []byte(`{"name":"deploy-app"}`), "/repo"); got != "deploy-app" {
		t.Fatalf("load_skill summary = %q, want deploy-app", got)
	}
	if got := formatToolSummary("load_skill", []byte(`{"name":"deploy-app","path":"references/checklist.md"}`), "/repo"); got != "deploy-app · references/checklist.md" {
		t.Fatalf("load_skill path summary = %q", got)
	}

	app := NewApp(Config{Model: "deepseek/deepseek-flash", PermissionMode: "ask"})
	// Verify PickerSkill selection prefills composer cleanly.
	cmd := app.applyPickerChoice(PickerSkill, PickerItem{
		ID:      "deploy-app",
		Title:   "deploy-app",
		Payload: runtime.SkillMeta{Name: "deploy-app", Description: "Deploy services", Path: "/tmp/deploy-app/SKILL.md"},
	})
	if cmd == nil {
		t.Fatal("expected announcement cmd on skill choice")
	}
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
	if got := formatToolSummary("docs__search", []byte(`{"query":"auth","limit":3}`), "/repo"); got != `limit=3 query="auth"` {
		t.Fatalf("MCP tool summary = %q", got)
	}
	if got := formatToolSummary("mcp_read_resource", []byte(`{"server":"docs","uri":"doc://intro"}`), "/repo"); got != "docs doc://intro" {
		t.Fatalf("mcp_read_resource summary = %q", got)
	}
	if !isKnownSlashCommand("/mcp") {
		t.Fatal("expected /mcp to be registered as a known slash command")
	}
}

func TestApprovalCardDangerousWrapRejectWithReasonAndPersist(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "ask"})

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
	card := app.run.renderApprovalCard("", app.theme, 72)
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
	if cmd == nil {
		t.Fatalf("expected audit line println cmd on rejection")
	}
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
	if cmd == nil {
		t.Fatalf("expected audit line println cmd on global allow")
	}
	dec2 := <-replyCh2
	if !dec2.Allowed || !dec2.AllowAlways {
		t.Fatalf("expected AllowAlways decision, got %+v", dec2)
	}
}

func TestBridgePolicyHooksAndSessionScopes(t *testing.T) {
	b := NewBridge()
	b.BindPolicy(PolicyHooks{
		ConfigPath: "/tmp/agsh.json",
		IsReadOnlyTool: func(name string, _ json.RawMessage) bool {
			return name == "custom_ro"
		},
	})
	if !b.IsReadOnlyTool("custom_ro", nil) {
		t.Fatal("expected BindPolicy IsReadOnlyTool hook to be consulted")
	}
	cfgPath, _, _ := b.PermissionSummary()
	if cfgPath != "/tmp/agsh.json" {
		t.Fatalf("ConfigPath = %q, want /tmp/agsh.json", cfgPath)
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
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "ask"})
	replyCh := make(chan tool.QuestionAnswer, 1)
	m, _ := app.Update(questionReqMsg{
		Req: tool.QuestionRequest{
			Question:      "How should I commit?",
			Options:       []tool.QuestionOption{{Label: "Single commit"}, {Label: "Split commits"}},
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
	if app.run.question != nil || cmd == nil {
		t.Fatalf("expected question resolved with audit line")
	}
	ans := <-replyCh
	if ans.Selected != "Single commit" || ans.Cancelled {
		t.Fatalf("unexpected answer: %+v", ans)
	}
}

func TestRunViewIntermediateNarrationAndReadOnlyGrouping(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)

	rv.ApplyEvent(runtime.Event{Type: runtime.EventTextDelta, Delta: "Checking staged diff first."}, "/repo", nil, th, 100)
	flushed := rv.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "t1", Name: "bash", Input: []byte(`{"command":"git status --short"}`)},
	}, "/repo", nil, th, 100)
	if !strings.Contains(flushed, "Checking staged diff first.") {
		t.Fatalf("expected intermediate narration flushed on tool start, got %q", flushed)
	}

	if out := rv.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 15,
		ToolResult: &runtime.ToolResult{ToolCallID: "t1", Name: "bash", Content: "M a.go"},
	}, "/repo", nil, th, 100); out != "" {
		t.Fatalf("expected read-only tool buffered, got %q", out)
	}

	rv.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "t2", Name: "read", Input: []byte(`{"path":"/repo/main.go"}`)},
	}, "/repo", nil, th, 100)
	if out := rv.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 10,
		ToolResult: &runtime.ToolResult{ToolCallID: "t2", Name: "read", Content: "package main"},
	}, "/repo", nil, th, 100); out != "" {
		t.Fatalf("expected second read-only tool buffered, got %q", out)
	}

	summary := rv.ApplyEvent(runtime.Event{
		Type:     runtime.EventToolStart,
		ToolCall: &runtime.ToolCall{ID: "t3", Name: "bash", Input: []byte(`{"command":"git commit -m hi"}`)},
	}, "/repo", nil, th, 100)
	if !strings.Contains(summary, "explored 2 items") || !strings.Contains(summary, "25ms") {
		t.Fatalf("expected grouped read-only summary, got %q", summary)
	}
}

func TestComposerStaysVisibleForMidRunSteer(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "ask"})
	app.run.Start(nil)
	app.composer.SetPlaceholder("Type to steer mid-run… (Enter sends immediately)")

	v := app.View()
	if v.Cursor == nil {
		t.Fatalf("expected composer cursor active while running for mid-run steering")
	}
	if !strings.Contains(ansi.Strip(v.Content), "Type to steer mid-run") {
		t.Fatalf("expected steering placeholder in live view:\n%s", v.Content)
	}

	// Slash commands (other than /help and /permissions) should be blocked mid-run rather than sent as steer.
	app.composer.ta.SetValue("/new")
	m, cmd := app.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	app = m.(*App)
	if cmd == nil {
		t.Fatalf("expected warning println cmd when running /new mid-run")
	}
}

func TestConcurrentQuestionAndApprovalQueue(t *testing.T) {
	app := NewApp(Config{Model: "openai/gpt-5", PermissionMode: "ask"})

	q1Ch := make(chan tool.QuestionAnswer, 1)
	q2Ch := make(chan tool.QuestionAnswer, 1)
	m, _ := app.Update(questionReqMsg{
		Req:     tool.QuestionRequest{Question: "Q1?", Options: []tool.QuestionOption{{Label: "A"}}},
		ReplyCh: q1Ch,
	})
	app = m.(*App)
	m, _ = app.Update(questionReqMsg{
		Req:     tool.QuestionRequest{Question: "Q2?", Options: []tool.QuestionOption{{Label: "B"}}},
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
	if got := compactBashLabel("git status --short && echo --- && git log"); got != "git status --short" {
		t.Fatalf("compactBashLabel = %q", got)
	}
	// Truncation mid-quote should not leave unbalanced quote/escape residue.
	cleaned := compactBashLabel(`grep -rn "Mode()\|DefaultEngine" agsh/`)
	if strings.Count(cleaned, `"`)%2 != 0 || strings.HasSuffix(cleaned, `\`) {
		t.Fatalf("unclean truncated label: %q", cleaned)
	}
}

func TestStructuredAgshMetaAvoidsDisplayReparse(t *testing.T) {
	// Even if a commit message contains `; rm x` or `$5`, structured metadata from agsh
	// keeps dangerous=false and preserves the git commit scope without re-parsing display text.
	dangerous, scopeKey, scopeLabel, allKeys, _ := resolveApprovalMeta(runtime.ToolCall{
		Name:  "bash",
		Input: []byte(`{"command":"git commit -m \"fix $5; rm x\""}`),
		Meta: map[string]any{
			"agsh_structured": true,
			"dangerous":       false,
			"scope_key":       "bash:git commit",
			"scope_label":     "git commit",
			"scope_keys":      []string{"bash:git commit"},
		},
	}, "mutating command")
	if dangerous || scopeKey != "bash:git commit" || scopeLabel != "git commit" || len(allKeys) != 1 {
		t.Fatalf("structured meta not honored: dangerous=%v key=%q label=%q keys=%v", dangerous, scopeKey, scopeLabel, allKeys)
	}
}

func TestExploringStatusSingularAndNoTrailingSeparator(t *testing.T) {
	th := DefaultTheme()
	rv := newRunView()
	rv.Start(nil)
	rv.statusText = ""
	rv.ro.count = 1
	live := ansi.Strip(rv.View(NewApp(Config{}).spin, "", th, 80))
	if !strings.Contains(live, "1 read-only op)") || strings.Contains(live, "· )") {
		t.Fatalf("unexpected Exploring status line: %q", live)
	}
}

func TestIsKnownSlashCommandAllowsPathsAsSteer(t *testing.T) {
	if !isKnownSlashCommand("/new") || !isKnownSlashCommand("/help") || !isKnownSlashCommand("/permissions") {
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
	}, "/repo", nil, th, 80)
	out := rv.ApplyEvent(runtime.Event{
		Type:       runtime.EventToolEnd,
		DurationMs: 5,
		ToolResult: &runtime.ToolResult{
			ToolCallID: "q1",
			Name:       "ask_user",
			Content:    "User cancelled the question without selecting an option. Stop and wait for further instruction.",
			IsError:    true,
		},
	}, "/repo", nil, th, 80)
	if out != "" {
		t.Fatalf("expected cancelled ask_user tool end to suppress duplicate error line, got %q", out)
	}
}

type noopProvider struct{}

func (noopProvider) ID() string { return "noop" }
func (noopProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	return nil, nil
}
func (noopProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) { return nil, nil }

func TestModelsLoadedSyncsActiveAgentContextWindow(t *testing.T) {
	ag, err := runtime.New(
		runtime.WithProvider(noopProvider{}),
		runtime.WithContextWindow(200_000),
	)
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(Config{
		Agent: ag,
		Model: "compat/deepseek-flash",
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
