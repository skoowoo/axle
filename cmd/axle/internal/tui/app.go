package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/google/uuid"
	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/mcpclient"
	"github.com/skoowoo/axle/observe"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	sessionstore "github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
)

type Config struct {
	Harness                *axle.Harness
	Models                 host.ModelCatalog
	Sessions               host.SessionCatalog
	MCP                    host.MCPInspector
	Skills                 []skill.Source
	Bridge                 *Bridge
	ContextRecorder        *observe.ContextRecorder
	Cwd                    string
	NoWorkspace            bool
	IsTempWorkspace        bool
	SessionID              string
	Model                  string
	Reasoning              runtime.ReasoningEffort
	PermissionMode         string
	StartupNotices         []string
	OnModelChange          func(model string) error
	OnPermissionModeChange func(mode permission.Mode) error
}

type App struct {
	cfg    Config
	theme  Theme
	width  int
	height int

	composer composer
	run      runView
	spin     spinner.Model
	picker   *Picker

	details        bool
	hasActivity    bool
	glance         workspaceGlance
	suggestionIdx  int
	skillCount     int
	mcpConnected   int
	welcomeNotices []string

	cachedModels     []runtime.ModelInfo
	lastInputTokens  int
	lastCacheRead    int
	lastTotalIn      int
	lastCtrlC        time.Time
	spinnerActive    bool
	transcript       []transcriptEntry
	transcriptOffset int
	transcriptFollow bool
}

func NewApp(cfg Config) *App {
	if cfg.SessionID == "" {
		cfg.SessionID = uuid.NewString()
	}
	if strings.TrimSpace(cfg.PermissionMode) == "" {
		cfg.PermissionMode = string(permission.ModeStandard)
	}
	cfg.Reasoning = runtime.NormalizeReasoningEffort(cfg.Reasoning)
	// Start immediately with a non-blocking dark theme; Init() queries the terminal
	// asynchronously via tea.RequestBackgroundColor and updates to light if needed.
	th := NewTheme(true)
	sp := spinner.New()
	sp.Spinner = spinner.MiniDot

	notices := make([]string, 0, len(cfg.StartupNotices))
	for _, note := range cfg.StartupNotices {
		if trimmed := strings.TrimSpace(note); trimmed != "" {
			notices = append(notices, trimmed)
		}
	}
	mcpConnected := 0
	if cfg.MCP != nil {
		for _, st := range cfg.MCP.Statuses() {
			if st.Connected {
				mcpConnected++
			} else {
				notices = append(notices, fmt.Sprintf("MCP %s offline: %s", st.Name, truncateDisplay(st.Error, 96)))
			}
		}
	}
	skillCount := 0
	if list, err := skill.List(context.Background(), cfg.Skills...); err == nil {
		skillCount = len(list)
	}

	return &App{
		cfg:              cfg,
		theme:            th,
		width:            80,
		height:           24,
		composer:         newComposer(th),
		run:              newRunView(),
		spin:             sp,
		glance:           inspectWorkspace(cfg.Cwd, cfg.NoWorkspace, cfg.IsTempWorkspace),
		suggestionIdx:    -1,
		skillCount:       skillCount,
		mcpConnected:     mcpConnected,
		welcomeNotices:   notices,
		transcriptFollow: true,
	}
}

func Run(cfg Config) error {
	app := NewApp(cfg)
	p := tea.NewProgram(app)
	if cfg.Bridge != nil {
		cfg.Bridge.Attach(p)
	}
	_, err := p.Run()
	return err
}

func (a *App) Init() tea.Cmd {
	return tea.Batch(
		tea.RequestBackgroundColor,
		a.fetchModelsCmd(false),
		a.loadHistoryCmd(a.cfg.SessionID, ""),
	)
}

func (a *App) ensureSpinner() tea.Cmd {
	if !a.run.NeedsSpinner() || a.spinnerActive {
		return nil
	}
	a.spinnerActive = true
	return a.spin.Tick
}

func (a *App) banner() string {
	loc := ShortenHome(a.cfg.Cwd)
	if a.cfg.NoWorkspace {
		loc = "no workspace"
	} else if a.cfg.IsTempWorkspace || loc == "" {
		loc = "temp workspace"
	}
	return fmt.Sprintf("%s  %s  %s",
		a.theme.Bold.Render("axle"),
		a.theme.Muted.Render(loc),
		renderPermissionModeBadge(a.cfg.PermissionMode, a.theme),
	)
}

// println appends a plain transcript block. The fullscreen frame redraws it
// at the current width, so callers never print into terminal scrollback.
func (a *App) println(s string) tea.Cmd {
	a.appendTranscript(plainEntry(s))
	return nil
}

func (a *App) appendTranscript(entries ...transcriptEntry) {
	for _, entry := range entries {
		if strings.TrimSpace(entry.text) == "" {
			continue
		}
		a.transcript = append(a.transcript, entry)
	}
	if a.transcriptFollow {
		a.transcriptOffset = 0
	}
}

func (a *App) scrollTranscript(delta int) {
	live := ""
	if a.run.pending == nil && a.run.question == nil {
		live, _ = a.run.View(a.spin, a.cfg.Cwd, a.theme, a.width, a.height)
	}
	lines := transcriptLines(a.transcript, live, a.theme, a.width)
	bodyHeight := max(a.height-5, 1)
	_, offset, _ := viewportSlice(lines, bodyHeight, a.transcriptOffset, a.transcriptFollow)
	a.transcriptFollow = false
	a.transcriptOffset = offset + delta
	if a.transcriptOffset < 0 {
		a.transcriptOffset = 0
	}
}

func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		a.theme = NewTheme(msg.IsDark())
		a.composer.SetTheme(a.theme)
		return a, nil

	case tea.WindowSizeMsg:
		a.width, a.height = msg.Width, msg.Height
		a.composer.SetWidth(msg.Width)
		return a, nil

	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelUp:
			a.scrollTranscript(-3)
		case tea.MouseWheelDown:
			a.scrollTranscript(3)
		}
		return a, nil

	case spinner.TickMsg:
		if !a.run.NeedsSpinner() {
			a.spinnerActive = false
			return a, nil
		}
		var cmd tea.Cmd
		a.spin, cmd = a.spin.Update(msg)
		return a, cmd

	case modelsLoadedMsg:
		if msg.Err == nil && len(msg.Models) > 0 {
			a.cachedModels = msg.Models
			if a.cfg.Harness != nil && a.cfg.Model != "" {
				for _, m := range msg.Models {
					if m.ID == a.cfg.Model && m.ContextWindow > 0 {
						a.cfg.Harness.SetContextWindow(m.ContextWindow)
						break
					}
				}
			}
		}
		if msg.Open {
			return a, a.openModelPicker()
		}
		return a, nil

	case sessionsLoadedMsg:
		if msg.Err != nil {
			return a, a.println(a.theme.Warning.Render("· failed to list sessions: " + msg.Err.Error()))
		}
		if msg.Open {
			a.openSessionPicker(msg.Sessions)
		}
		return a, nil

	case historyLoadedMsg:
		if msg.Err != nil {
			return a, a.println(a.theme.Warning.Render("· failed to load session: " + msg.Err.Error()))
		}
		if lastIn := latestHistoryInputTokens(msg.Records); lastIn > 0 {
			a.lastInputTokens = lastIn
		}
		entries := formatHistory(msg.Records, a.theme)
		if len(entries) > 0 {
			if !a.hasActivity && msg.Announce == "" {
				a.appendTranscript(plainEntry(a.banner()))
				for _, note := range a.welcomeNotices {
					a.appendTranscript(plainEntry(a.theme.Warning.Render("· " + note)))
				}
			}
			a.hasActivity = true
		}
		if msg.Announce != "" {
			a.hasActivity = true
			a.appendTranscript(plainEntry(msg.Announce))
		}
		a.appendTranscript(entries...)
		return a, nil

	case compactDoneMsg:
		if msg.Err != nil {
			return a, a.println(a.theme.Danger.Render("· compact failed: " + msg.Err.Error()))
		}
		return a, a.println(a.theme.Muted.Render("· context compacted"))

	case approvalReqMsg:
		if flushed := a.run.FlushPendingReadOnly(a.theme, a.width); flushed != "" {
			a.appendTranscript(plainEntry(flushed))
		}
		a.run.EnqueueApproval(msg)
		a.composer.Blur()
		return a, nil

	case questionReqMsg:
		if flushed := a.run.FlushPendingReadOnly(a.theme, a.width); flushed != "" {
			a.appendTranscript(plainEntry(flushed))
		}
		a.run.StartQuestion(msg)
		a.composer.Blur()
		return a, nil

	case noticeMsg:
		if msg.Warning {
			return a, a.println(a.theme.Warning.Render(msg.Text))
		}
		return a, a.println(a.theme.Muted.Render(msg.Text))

	case agentEventMsg:
		if msg.Event.Type == runtime.EventUsage && msg.Event.Usage != nil {
			if pt := msg.Event.Usage.PromptTokens(); pt > 0 {
				a.lastInputTokens = pt
			}
			if msg.Event.Usage.InputTokens > 0 {
				a.lastTotalIn = msg.Event.Usage.InputTokens
				a.lastCacheRead = msg.Event.Usage.CacheReadTokens
			}
		}
		a.appendTranscript(a.run.ApplyEvent(msg.Event, a.cfg.Cwd, a.theme, a.width)...)
		return a, a.ensureSpinner()

	case runDoneMsg:
		a.spinnerActive = false
		if msg.Err == nil && msg.Result != nil && msg.Result.TotalUsage.Total() > 0 {
			a.lastInputTokens = msg.Result.LastInputTokens
			a.lastCacheRead = msg.Result.TotalUsage.CacheReadTokens
			a.lastTotalIn = msg.Result.TotalUsage.InputTokens
		}
		a.appendTranscript(a.run.Finish(msg.Result, msg.Err, a.theme, a.width)...)
		a.composer.SetRunning(false)
		a.composer.SetPlaceholder(idlePlaceholderForWidth(a.width))
		if a.picker == nil {
			a.composer.Focus()
		}
		return a, nil

	case tea.PasteMsg:
		if a.picker != nil {
			a.picker.Paste(msg.Content)
			return a, nil
		}
		if a.run.pending == nil && a.run.question == nil {
			return a, a.composer.UpdateNonKey(msg)
		}
		return a, nil

	case tea.KeyPressMsg:
		return a.handleKey(msg)
	}

	if a.picker == nil && a.run.pending == nil && a.run.question == nil {
		return a, a.composer.UpdateNonKey(msg)
	}
	return a, nil
}

func (a *App) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if a.picker == nil && a.run.pending == nil && a.run.question == nil && len(a.composer.matchingSlash()) == 0 {
		switch msg.String() {
		case "pgup":
			a.scrollTranscript(-max(a.height/2, 1))
			return a, nil
		case "pgdown":
			a.scrollTranscript(max(a.height/2, 1))
			return a, nil
		}
	}

	if handled, audit := a.run.HandleApprovalKey(msg, a.cfg.Cwd, a.theme, a.width); handled {
		var cmds []tea.Cmd
		if a.run.pending == nil && a.run.question == nil {
			a.composer.Focus()
			if sc := a.ensureSpinner(); sc != nil {
				cmds = append(cmds, sc)
			}
		}
		if audit != "" {
			cmds = append(cmds, a.println(audit))
		}
		return a, tea.Batch(cmds...)
	}

	if handled, audit := a.run.HandleQuestionKey(msg, a.theme, a.width); handled {
		var cmds []tea.Cmd
		if a.run.pending == nil && a.run.question == nil {
			a.composer.Focus()
			if sc := a.ensureSpinner(); sc != nil {
				cmds = append(cmds, sc)
			}
		}
		if audit != "" {
			cmds = append(cmds, a.println(audit))
		}
		return a, tea.Batch(cmds...)
	}

	if a.picker != nil {
		chosen, closed := a.picker.Update(msg)
		if closed {
			kind := a.picker.Kind
			a.picker = nil
			a.composer.Focus()
			if chosen != nil {
				return a, a.applyPickerChoice(kind, *chosen)
			}
		}
		return a, nil
	}

	switch msg.String() {
	case "ctrl+c":
		if a.run.running {
			a.run.Cancel()
			return a, nil
		}
		if strings.TrimSpace(a.composer.Value()) != "" {
			a.composer.Reset()
			a.suggestionIdx = -1
			return a, nil
		}
		if time.Since(a.lastCtrlC) < 2*time.Second {
			return a, tea.Quit
		}
		a.lastCtrlC = time.Now()
		return a, a.println(a.theme.Muted.Render("· press Ctrl+C again to quit"))
	case "ctrl+o":
		return a, a.toggleDetails()
	case "shift+tab":
		if len(a.composer.matchingSlash()) == 0 {
			if a.run.running {
				return a, a.println(a.theme.Muted.Render("· finish or stop the current run before switching permission mode"))
			}
			return a, a.cyclePermissionMode()
		}
	}

	if a.run.running {
		submitted, cmd := a.composer.HandleKey(msg)
		if submitted != "" {
			fields := strings.Fields(submitted)
			if len(fields) > 0 && isMidRunAllowedSlash(fields[0]) {
				return a, a.handleSlash(submitted)
			}
			if len(fields) > 0 && isKnownSlashCommand(fields[0]) {
				return a, a.println(a.theme.Warning.Render("· slash commands are disabled mid-run (press Ctrl+C to stop first)"))
			}
			if a.steerRun(submitted) {
				return a, a.println(a.theme.Accent.Render("  ↳ steer: ") + submitted)
			}
			return a, a.println(a.theme.Warning.Render("  · run is finishing; message not queued"))
		}
		return a, cmd
	}

	// On a fresh Welcome Card, Tab cycles starter suggestions and Esc clears an unmodified suggestion.
	if !a.hasActivity && len(a.glance.Suggestions) > 0 && len(a.composer.matchingSlash()) == 0 {
		val := a.composer.Value()
		holdingSuggestion := a.suggestionIdx >= 0 && a.suggestionIdx < len(a.glance.Suggestions) && val == a.glance.Suggestions[a.suggestionIdx]
		if msg.Code == tea.KeyTab && (val == "" || holdingSuggestion) {
			a.suggestionIdx = (a.suggestionIdx + 1) % len(a.glance.Suggestions)
			a.composer.SetValue(a.glance.Suggestions[a.suggestionIdx])
			return a, nil
		}
		if msg.Code == tea.KeyEsc && holdingSuggestion {
			a.composer.Reset()
			a.suggestionIdx = -1
			return a, nil
		}
	}

	submitted, cmd := a.composer.HandleKey(msg)
	if a.suggestionIdx >= 0 && (a.suggestionIdx >= len(a.glance.Suggestions) || a.composer.Value() != a.glance.Suggestions[a.suggestionIdx]) {
		a.suggestionIdx = -1
	}
	if submitted != "" {
		if strings.HasPrefix(submitted, "/") {
			return a, a.handleSlash(submitted)
		}
		return a, a.startRun(submitted)
	}
	return a, cmd
}

func (a *App) handleSlash(raw string) tea.Cmd {
	fields := strings.Fields(raw)
	switch fields[0] {
	case "/exit":
		return tea.Quit
	case "/clear":
		a.transcript = nil
		a.transcriptOffset = 0
		a.transcriptFollow = true
		return nil
	case "/help":
		var sb strings.Builder
		sb.WriteString(a.theme.Bold.Render("Commands") + "\n")
		for _, c := range slashCommands {
			fmt.Fprintf(&sb, "  %-19s %s\n", a.theme.Accent.Render(c.Name), a.theme.Muted.Render(c.Desc))
		}
		return a.println(strings.TrimRight(sb.String(), "\n"))
	case "/session-new":
		a.cfg.SessionID = uuid.NewString()
		a.resetUsageStats()
		a.hasActivity = false
		a.suggestionIdx = -1
		a.glance = inspectWorkspace(a.cfg.Cwd, a.cfg.NoWorkspace, a.cfg.IsTempWorkspace)
		return a.println(a.theme.Muted.Render("· new session → " + a.cfg.SessionID[:8]))
	case "/model":
		if len(fields) >= 2 {
			return a.switchModel(fields[1], 0)
		}
		if len(a.cachedModels) > 0 {
			return a.openModelPicker()
		}
		return a.fetchModelsCmd(true)
	case "/permission-mode":
		return a.handlePermissionModeSlash(fields[1:])
	case "/permission-rules":
		return a.handlePermissionRulesSlash(fields[1:])
	case "/details":
		return a.toggleDetails()
	case "/skills":
		return a.handleSkillsSlash(fields[1:])
	case "/mcp":
		return a.handleMCPSlash(fields[1:])
	case "/session-resume":
		return a.fetchSessionsCmd(true)
	case "/session-fork":
		return a.handleSessionForkSlash(fields[1:])
	case "/session-rename":
		return a.handleSessionRenameSlash(fields[1:])
	case "/session-compact":
		return a.compactCmd()
	case "/context-inspect":
		return a.handleContextInspectSlash(fields[1:])
	case "/context-dump":
		return a.handleContextDumpSlash(fields[1:])
	case "/reasoning":
		efforts := runtime.ReasoningEfforts()
		levels := make([]string, len(efforts))
		for i, lv := range efforts {
			levels[i] = string(lv)
		}
		if len(fields) >= 2 {
			parsed, ok := runtime.ParseReasoningEffort(fields[1])
			if !ok {
				return a.println(a.theme.Warning.Render("· invalid reasoning level: " + fields[1] + " (want: " + strings.Join(levels, "|") + ")"))
			}
			a.cfg.Reasoning = parsed
			return a.println(a.theme.Muted.Render("· reasoning → " + string(a.cfg.Reasoning)))
		}
		items := make([]PickerItem, 0, len(levels))
		for _, lv := range levels {
			items = append(items, PickerItem{ID: lv, Title: lv, Current: string(a.cfg.Reasoning) == lv})
		}
		a.openPicker(NewPicker(PickerReasoning, "Reasoning Effort", items))
		return nil
	default:
		return a.println(a.theme.Warning.Render("· unknown command: " + fields[0] + " (try /help)"))
	}
}

func (a *App) handleSkillsSlash(args []string) tea.Cmd {
	list, err := skill.List(context.Background(), a.cfg.Skills...)
	if err != nil {
		return a.println(a.theme.Warning.Render("· failed to list skills: " + err.Error()))
	}
	if len(list) == 0 {
		return a.println(a.theme.Muted.Render("· no Agent Skills discovered (add SKILL.md under .agents/skills or ~/.agents/skills)"))
	}
	if len(args) > 0 {
		target := strings.TrimSpace(args[0])
		for _, sk := range list {
			if sk.Name == target {
				return a.println(a.renderSkillCard(sk))
			}
		}
		return a.println(a.theme.Warning.Render("· skill not found: " + target + " (run /skills to browse)"))
	}
	items := make([]PickerItem, 0, len(list))
	for _, sk := range list {
		items = append(items, PickerItem{
			ID:      sk.Name,
			Title:   sk.Name,
			Meta:    strings.Join(strings.Fields(sk.Description), " "),
			Payload: sk,
		})
	}
	a.openPicker(NewPicker(PickerSkill, "Agent Skills", items))
	return nil
}

func (a *App) renderSkillCard(sk skill.Meta) string {
	var sb strings.Builder
	sb.WriteString(a.theme.Accent.Bold(true).Render(sk.Name) + "\n")
	for _, line := range wrapLines(strings.Join(strings.Fields(sk.Description), " "), min(max(contentWidth(a.width)-4, 1), 84), 4) {
		sb.WriteString("  " + line + "\n")
	}
	if sk.Path != "" {
		sb.WriteString(a.theme.Muted.Render("  path: ") + a.theme.Muted.Render(ShortenHome(sk.Path)) + "\n")
	}
	if sk.Compatibility != "" {
		sb.WriteString(a.theme.Muted.Render("  compatibility: ") + sk.Compatibility + "\n")
	}
	if len(sk.AllowedTools) > 0 {
		sb.WriteString(a.theme.Muted.Render("  allowed-tools: ") + strings.Join(sk.AllowedTools, ", ") + "\n")
	}
	if res := skill.ListResources(context.Background(), sk.Name, a.cfg.Skills...); len(res) > 0 {
		sb.WriteString(a.theme.Muted.Render("  resources: ") + strings.Join(res, ", ") + "\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (a *App) handleMCPSlash(args []string) tea.Cmd {
	if a.cfg.MCP == nil {
		return a.println(a.theme.Muted.Render("· no MCP servers configured (use `axle mcp add` or config.toml)"))
	}
	statuses := a.cfg.MCP.Statuses()
	if len(statuses) == 0 {
		return a.println(a.theme.Muted.Render("· no MCP servers configured (use `axle mcp add` or config.toml)"))
	}
	if len(args) > 0 {
		target := strings.TrimSpace(args[0])
		for _, st := range statuses {
			if st.Name == target {
				return a.println(a.renderMCPServerCard(st))
			}
		}
		return a.println(a.theme.Warning.Render("· MCP server not found: " + target + " (run /mcp to browse)"))
	}

	items := make([]PickerItem, 0, len(statuses))
	for _, st := range statuses {
		var meta string
		if st.Connected {
			parts := []string{fmt.Sprintf("%d tools", st.ToolCount)}
			if st.Transport != "" {
				parts = append([]string{st.Transport}, parts...)
			}
			meta = strings.Join(parts, " · ")
		} else {
			meta = "offline · " + st.Error
		}
		items = append(items, PickerItem{
			ID:      st.Name,
			Title:   st.Name,
			Meta:    meta,
			Current: st.Connected,
			Payload: st,
		})
	}
	a.openPicker(NewPicker(PickerMCP, "MCP Servers", items))
	return nil
}

func (a *App) renderMCPServerCard(st mcpclient.ServerStatus) string {
	var sb strings.Builder
	if st.Connected {
		meta := fmt.Sprintf("%s · %d tools", st.Transport, st.ToolCount)
		if st.LatencyMs > 0 {
			meta += fmt.Sprintf(" · %dms", st.LatencyMs)
		}
		sb.WriteString(a.theme.Success.Render("✓ ") + a.theme.Accent.Bold(true).Render(st.Name) + "  " + a.theme.Muted.Render(meta) + "\n")
		tools := a.cfg.MCP.ServerTools(st.Name)
		if len(tools) == 0 {
			sb.WriteString("  " + a.theme.Muted.Render("(no tools exposed)") + "\n")
		} else {
			for _, tl := range tools {
				sp := tl.Spec()
				name := sp.Name
				if r := strings.TrimSpace(sp.Annotations.RemoteName); r != "" {
					name = r
				}
				tag := ""
				if sp.ReadOnly {
					tag += " " + a.theme.Success.Render("[readonly]")
				}
				if sp.Annotations.Destructive {
					tag += " " + a.theme.Danger.Render("[destructive]")
				}
				desc := ""
				if sp.Description != "" {
					desc = "  " + a.theme.Muted.Render(truncateDisplay(sp.Description, 56))
				}
				sb.WriteString("  " + a.theme.Bold.Render(name) + tag + desc + "\n")
			}
		}
	} else {
		sb.WriteString(a.theme.Danger.Render("✗ ") + a.theme.Danger.Bold(true).Render(st.Name) + "  " + a.theme.Muted.Render("offline") + "\n")
		sb.WriteString("  " + a.theme.Danger.Render(st.Error) + "\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (a *App) handleSessionForkSlash(args []string) tea.Cmd {
	newID, err := a.forkSession()
	if err != nil {
		return a.println(a.theme.Warning.Render("· fork failed: " + err.Error()))
	}
	title := strings.TrimSpace(strings.Join(args, " "))
	if title != "" && a.cfg.Sessions != nil {
		_ = a.cfg.Sessions.Rename(context.Background(), newID, title)
	}
	a.cfg.SessionID = newID
	short := newID
	if len(short) > 12 {
		short = short[:12]
	}
	return a.println(a.theme.Success.Render("· forked → session " + short))
}

func (a *App) handleSessionRenameSlash(args []string) tea.Cmd {
	title := strings.TrimSpace(strings.Join(args, " "))
	if title == "" {
		return a.println(a.theme.Warning.Render("· usage: /session-rename <title>"))
	}
	if a.cfg.Sessions == nil {
		return a.println(a.theme.Warning.Render("· session persistence is disabled"))
	}
	if err := a.cfg.Sessions.Rename(context.Background(), a.cfg.SessionID, title); err != nil {
		return a.println(a.theme.Warning.Render("· rename failed: " + err.Error()))
	}
	return a.println(a.theme.Muted.Render("· session renamed → " + title))
}

func (a *App) handlePermissionRulesSlash(args []string) tea.Cmd {
	if a.cfg.Bridge == nil {
		return a.println(a.theme.Muted.Render("· permission bridge is not active"))
	}
	if len(args) > 0 {
		return a.println(a.theme.Warning.Render("· usage: /permission-rules (edit .axle/permissions.json or ~/.config/axle/permissions.json to customize rules)"))
	}
	cfgPath, saved, sess := a.cfg.Bridge.PermissionSummary()
	var sb strings.Builder
	sb.WriteString(a.theme.Bold.Render("Active Permission Rules") + "\n")
	if cfgPath != "" {
		sb.WriteString(a.theme.Muted.Render("  config: ") + ShortenHome(cfgPath) + "\n")
	} else {
		sb.WriteString(a.theme.Muted.Render("  config: ") + "built-in default (create .axle/permissions.json or ~/.config/axle/permissions.json to customize)\n")
	}
	if len(saved) > 0 {
		sb.WriteString(a.theme.Muted.Render("  saved to permissions.json: ") + strings.Join(saved, ", ") + "\n")
	}
	if len(sess) > 0 {
		sb.WriteString(a.theme.Muted.Render("  session allows: ") + strings.Join(sess, ", ") + "\n")
	}
	if len(saved) == 0 && len(sess) == 0 {
		sb.WriteString(a.theme.Muted.Render("  approve with [a] session or [p] save to permissions.json"))
	}
	return a.println(strings.TrimRight(sb.String(), "\n"))
}

func (a *App) handleContextDumpSlash(args []string) tea.Cmd {
	if a.cfg.ContextRecorder == nil {
		return a.println(a.theme.Muted.Render("· context recorder is not active"))
	}
	snap, ok := a.cfg.ContextRecorder.LastSnapshot()
	if !ok {
		return a.println(a.theme.Muted.Render("· no model request recorded yet (send a message first)"))
	}

	outPath := strings.TrimSpace(strings.Join(args, " "))
	if outPath == "" {
		sid := snap.Request.SessionID
		if len(sid) > 8 {
			sid = sid[:8]
		}
		if sid == "" {
			sid = "session"
		}
		outPath = filepath.Join(os.TempDir(), fmt.Sprintf("axle-context-%s-step%d.md", sid, snap.Step))
	} else if outPath == "~" || strings.HasPrefix(outPath, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if outPath == "~" {
				outPath = home
			} else {
				outPath = filepath.Join(home, outPath[2:])
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return a.println(a.theme.Danger.Render("· context dump failed: " + err.Error()))
	}
	content := observe.FormatRequest(snap.Request, observe.FormatOptions{
		Step:           snap.Step,
		PrevPrefixHash: snap.PrevPrefixHash,
		Full:           true,
		Response:       snap.Response,
	})
	if err := os.WriteFile(outPath, []byte(content), 0o600); err != nil {
		return a.println(a.theme.Danger.Render("· context dump failed: " + err.Error()))
	}
	return a.println(a.theme.Success.Render("· context dumped → ") + ShortenHome(outPath))
}

func (a *App) handleContextInspectSlash(args []string) tea.Cmd {
	if len(args) > 0 {
		return a.println(a.theme.Warning.Render("· usage: /context-inspect (use /context-dump [path] to save full prompt)"))
	}
	if a.cfg.ContextRecorder == nil {
		return a.println(a.theme.Muted.Render("· context recorder is not active"))
	}
	req, step, prevHash, ok := a.cfg.ContextRecorder.Last()
	if !ok {
		return a.println(a.theme.Muted.Render("· no model request recorded yet (send a message first)"))
	}

	stats := observe.AnalyzeRequest(req)
	cacheLabel := "initial"
	if prevHash != "" {
		if prevHash == stats.PrefixHash {
			cacheLabel = a.theme.Success.Render("cache-hot ✓")
		} else {
			cacheLabel = a.theme.Warning.Render("prefix changed ⚠")
		}
	}

	cw := 0
	if a.cfg.Harness != nil {
		cw = a.cfg.Harness.ContextWindow()
	}
	tokenLine := fmt.Sprintf("~%s", formatTokens(stats.TotalTokens))
	if cw > 0 {
		tokenLine += fmt.Sprintf(" / %s (%d%%)", formatTokens(cw), stats.TotalTokens*100/cw)
	}

	toolNames := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		toolNames = append(toolNames, t.Name)
	}

	var sb strings.Builder
	sb.WriteString(a.theme.Bold.Render(fmt.Sprintf("Last Model Context (step %d)", step)) + "\n")
	sb.WriteString(a.theme.Muted.Render("  model:    ") + req.Model + "\n")
	sb.WriteString(a.theme.Muted.Render("  prefix:   ") + stats.PrefixHash + " (" + cacheLabel + ")\n")
	breakdown := fmt.Sprintf("  [system %s · tools %s · history %s · reminder %s]",
		formatTokens(stats.SystemTokens), formatTokens(stats.ToolTokens),
		formatTokens(stats.HistoryTokens), formatTokens(stats.ReminderTokens))
	if stats.ThoughtTokens > 0 {
		breakdown += fmt.Sprintf("  (thought %s)", formatTokens(stats.ThoughtTokens))
	}
	sb.WriteString(a.theme.Muted.Render("  tokens:   ") + tokenLine + a.theme.Muted.Render(breakdown) + "\n")
	sb.WriteString(a.theme.Muted.Render("  messages: ") + fmt.Sprintf("%d", stats.MessageCount))
	if stats.HasReminder {
		sb.WriteString(a.theme.Muted.Render(" (includes ephemeral <system-reminder>)"))
	}
	sb.WriteByte('\n')
	if len(toolNames) > 0 {
		sb.WriteString(a.theme.Muted.Render(fmt.Sprintf("  tools (%d): ", len(toolNames))) + strings.Join(toolNames, ", ") + "\n")
	}
	sb.WriteString(a.theme.Muted.Render("  tip:      run /context-dump [path] to save the full assembled prompt"))
	return a.println(sb.String())
}

func (a *App) startRun(prompt string) tea.Cmd {
	firstTurn := !a.hasActivity
	a.hasActivity = true
	a.suggestionIdx = -1

	runCtx, cancel := context.WithCancel(context.Background())
	a.run.Start(cancel)
	a.composer.SetRunning(true)
	a.composer.SetPlaceholder("Type to steer mid-run… (Enter sends immediately)")

	var echoParts []string
	if firstTurn {
		echoParts = append(echoParts, a.banner())
	}
	for _, part := range echoParts {
		a.appendTranscript(plainEntry(part))
	}
	a.appendTranscript(userEntry(prompt))
	runCmd := func() tea.Msg {
		res, err := a.runPrompt(runCtx, prompt)
		return runDoneMsg{Result: res, Err: err}
	}
	return tea.Batch(a.ensureSpinner(), runCmd)
}

func (a *App) toggleDetails() tea.Cmd {
	a.details = !a.details
	a.run.SetDetails(a.details)
	if !a.hasActivity && !a.run.running {
		return nil
	}
	if a.details {
		return a.println(a.theme.Muted.Render("· details ON (tokens, timings & raw tool calls)"))
	}
	return a.println(a.theme.Muted.Render("· details OFF (calm progress view)"))
}

// nextPermissionModeCycle cycles everyday permission modes on Shift+Tab without ever
// stepping accidentally into permissive mode. Use /permission-mode permissive for autonomous runs.
func nextPermissionModeCycle(current string) permission.Mode {
	_, _, cur := permissionModeDisplay(current)
	switch cur {
	case permission.ModeStandard:
		return permission.ModeReadOnly
	case permission.ModeReadOnly:
		return permission.ModeSupervised
	case permission.ModeSupervised:
		return permission.ModeStandard
	default:
		return permission.ModeStandard
	}
}

func (a *App) cyclePermissionMode() tea.Cmd {
	return a.setPermissionMode(nextPermissionModeCycle(a.cfg.PermissionMode))
}

func (a *App) handlePermissionModeSlash(args []string) tea.Cmd {
	if len(args) > 0 {
		parsed, ok := permission.ParseMode(args[0])
		if !ok {
			return a.println(a.theme.Warning.Render("· invalid permission mode: " + args[0] + " (want: readonly|supervised|standard|permissive)"))
		}
		return a.setPermissionMode(parsed)
	}
	_, _, cur := permissionModeDisplay(a.cfg.PermissionMode)
	modes := []permission.Mode{
		permission.ModeReadOnly,
		permission.ModeSupervised,
		permission.ModeStandard,
		permission.ModePermissive,
	}
	items := make([]PickerItem, 0, len(modes))
	for _, m := range modes {
		label, desc, _ := permissionModeDisplay(string(m))
		items = append(items, PickerItem{
			ID:      string(m),
			Title:   label,
			Meta:    desc,
			Current: cur == m,
		})
	}
	a.openPicker(NewPicker(PickerPermissionMode, "Permission Mode", items))
	return nil
}

func (a *App) setPermissionMode(mode permission.Mode) tea.Cmd {
	var err error
	if a.cfg.OnPermissionModeChange != nil {
		err = a.cfg.OnPermissionModeChange(mode)
	} else if a.cfg.Harness != nil {
		err = a.cfg.Harness.SetPermissionMode(mode)
	}
	if err != nil {
		return a.println(a.theme.Danger.Render("· failed to switch permission mode: " + err.Error()))
	}
	a.cfg.PermissionMode = string(mode)
	if !a.hasActivity {
		return nil
	}
	label, desc, _ := permissionModeDisplay(string(mode))
	return a.println(a.theme.Muted.Render(fmt.Sprintf("· permission mode → %s (%s)", label, desc)))
}

func (a *App) resetUsageStats() {
	a.lastInputTokens = 0
	a.lastCacheRead = 0
	a.lastTotalIn = 0
	if a.cfg.ContextRecorder != nil {
		a.cfg.ContextRecorder.Reset()
	}
}

func (a *App) openPicker(p *Picker) {
	a.picker = p
	a.composer.Blur()
}

func (a *App) openModelPicker() tea.Cmd {
	if len(a.cachedModels) == 0 {
		return a.println(a.theme.Warning.Render("· no configured providers found; set " + strings.Join(llmprovider.APIKeyEnvNames(), " / ")))
	}
	items := make([]PickerItem, 0, len(a.cachedModels))
	for _, m := range a.cachedModels {
		var tags []string
		if m.ContextWindow > 0 {
			tags = append(tags, formatTokens(m.ContextWindow))
		}
		if m.Vision {
			tags = append(tags, "vision")
		}
		if m.Reasoning {
			tags = append(tags, "reasoning")
		}
		items = append(items, PickerItem{
			ID:      m.ID,
			Title:   m.ID,
			Meta:    strings.Join(tags, " · "),
			Current: m.ID == a.cfg.Model,
			Payload: m,
		})
	}
	a.openPicker(NewPicker(PickerModel, "Select Model", items))
	return nil
}

func (a *App) openSessionPicker(sessions []sessionstore.SessionInfo) {
	items := make([]PickerItem, 0, len(sessions))
	for _, s := range sessions {
		short := s.ID
		if len(short) > 12 {
			short = short[:12]
		}
		meta := s.UpdatedAt.Format("01-02 15:04")
		if label := s.DisplayTitle(); label != "" && label != "(empty)" {
			meta += " · " + label
		}
		if s.TurnCount > 0 {
			meta += fmt.Sprintf(" (%d turns)", s.TurnCount)
		}
		items = append(items, PickerItem{
			ID:      s.ID,
			Title:   short,
			Meta:    meta,
			Current: s.ID == a.cfg.SessionID,
		})
	}
	a.openPicker(NewPicker(PickerSession, "Resume Session", items))
}

func (a *App) applyPickerChoice(kind PickerKind, item PickerItem) tea.Cmd {
	switch kind {
	case PickerModel:
		cw := 0
		if m, ok := item.Payload.(runtime.ModelInfo); ok {
			cw = m.ContextWindow
		}
		return a.switchModel(item.ID, cw)
	case PickerPermissionMode:
		if parsed, ok := permission.ParseMode(item.ID); ok {
			return a.setPermissionMode(parsed)
		}
		return nil
	case PickerSession:
		a.cfg.SessionID = item.ID
		a.resetUsageStats()
		a.hasActivity = true
		return a.loadHistoryCmd(item.ID, a.theme.Muted.Render("· session → "+item.Title))
	case PickerReasoning:
		a.cfg.Reasoning = runtime.ReasoningEffort(item.ID)
		return a.println(a.theme.Muted.Render("· reasoning → " + item.ID))
	case PickerSkill:
		a.composer.SetValue("Use the " + item.ID + " skill to ")
		hint := "· skill → " + item.ID
		if sk, ok := item.Payload.(skill.Meta); ok && sk.Path != "" {
			hint += " (" + ShortenHome(sk.Path) + ")"
		}
		return a.println(a.theme.Muted.Render(hint))
	case PickerMCP:
		if st, ok := item.Payload.(mcpclient.ServerStatus); ok {
			return a.println(a.renderMCPServerCard(st))
		}
	}
	return nil
}

func (a *App) switchModel(id string, contextWindow int) tea.Cmd {
	a.cfg.Model = id
	if contextWindow <= 0 && a.cfg.Models != nil {
		if info, ok := a.cfg.Models.LookupModel(context.Background(), id); ok {
			contextWindow = info.ContextWindow
		}
	}
	if contextWindow > 0 && a.cfg.Harness != nil {
		a.cfg.Harness.SetContextWindow(contextWindow)
	}
	if a.cfg.OnModelChange != nil {
		if err := a.cfg.OnModelChange(id); err != nil {
			return a.println(a.theme.Warning.Render("· model → " + id + " (save failed: " + err.Error() + ")"))
		}
	}
	return a.println(a.theme.Muted.Render("· model → " + id))
}

func (a *App) fetchModelsCmd(open bool) tea.Cmd {
	return func() tea.Msg {
		if a.cfg.Models == nil {
			return modelsLoadedMsg{Open: open}
		}
		list, err := a.cfg.Models.ListModels(context.Background())
		return modelsLoadedMsg{Models: list, Err: err, Open: open}
	}
}

func (a *App) fetchSessionsCmd(open bool) tea.Cmd {
	return func() tea.Msg {
		if a.cfg.Sessions == nil {
			return sessionsLoadedMsg{Open: open}
		}
		list, err := a.cfg.Sessions.List()
		return sessionsLoadedMsg{Sessions: list, Err: err, Open: open}
	}
}

func (a *App) loadHistoryCmd(sessionID, announce string) tea.Cmd {
	return func() tea.Msg {
		if sessionID == "" {
			return historyLoadedMsg{SessionID: sessionID, Announce: announce}
		}
		recs, err := a.loadHistory(sessionID)
		return historyLoadedMsg{SessionID: sessionID, Records: recs, Err: err, Announce: announce}
	}
}

func (a *App) compactCmd() tea.Cmd {
	return func() tea.Msg {
		summary, err := a.compactSession()
		return compactDoneMsg{Summary: summary, Err: err}
	}
}

func formatHistory(records []runtime.Record, th Theme) []transcriptEntry {
	var entries []transcriptEntry
	for _, rec := range records {
		if rec.Kind == runtime.RecordCompact && rec.Summary != "" {
			entries = append(entries, plainEntry(th.Muted.Render("✦ "+rec.Summary)))
			continue
		}
		if rec.Kind != runtime.RecordMessage || rec.Message == nil {
			continue
		}
		switch rec.Message.Role {
		case runtime.RoleUser:
			if text := rec.Message.Text(); text != "" {
				entries = append(entries, userEntry(text))
			}
		case runtime.RoleAssistant:
			if text := rec.Message.Text(); text != "" {
				entries = append(entries, markdownEntry(text))
			}
		case runtime.RoleTool:
			for _, b := range rec.Message.Blocks {
				if b.ToolResult == nil {
					continue
				}
				mark := th.Success.Render("  ✓ ")
				if b.ToolResult.IsError {
					mark = th.Danger.Render("  ✗ ")
				}
				entries = append(entries, plainEntry(mark+b.ToolResult.Name))
			}
		}
	}
	return entries
}

func latestHistoryInputTokens(records []runtime.Record) int {
	last := 0
	for _, rec := range records {
		switch rec.Kind {
		case runtime.RecordCompact:
			last = 0
		case runtime.RecordMessage:
			if rec.Message != nil && rec.Message.Usage != nil {
				if pt := rec.Message.Usage.PromptTokens(); pt > 0 {
					last = pt
				}
			}
		}
	}
	return last
}

func (a *App) View() tea.View {
	var cursor *tea.Cursor
	status := a.statusBar()
	bottom := status
	bodyHeight := max(a.height-1, 1)

	showWelcome := !a.hasActivity && !a.run.running && a.picker == nil && a.run.pending == nil && a.run.question == nil && len(a.composer.matchingSlash()) == 0 && len(a.transcript) == 0

	switch {
	case a.run.pending != nil || a.run.question != nil:
		live, liveCur := a.run.View(a.spin, a.cfg.Cwd, a.theme, a.width, a.height)
		bottom = live + "\n" + status
		bodyHeight = max(a.height-strings.Count(bottom, "\n")-1, 0)
		if liveCur != nil {
			liveCur.Position.Y += bodyHeight
			cursor = liveCur
		}
	case a.picker != nil:
		picker := a.picker.View(a.theme, a.width, a.height)
		bottom = picker + "\n" + status
		bodyHeight = max(a.height-strings.Count(bottom, "\n")-1, 0)
		if c := a.picker.CursorPos(); c != nil {
			c.Position.X += 2
			c.Position.Y += bodyHeight + 1
			cursor = c
		}
	default:
		composerView, c := a.composer.View(a.theme, a.width, a.height)
		bottom = composerView + "\n" + status
		bodyHeight = max(a.height-strings.Count(bottom, "\n")-1, 0)
		if c != nil {
			c.Position.Y += bodyHeight
			cursor = c
		}
	}

	var body string
	if showWelcome {
		body = a.renderWelcomeCard(a.width)
		if bodyHeight > 0 && strings.Count(body, "\n")+1 > bodyHeight {
			body = a.renderWelcomeCardCompact(a.width)
		}
	} else {
		live := ""
		if a.run.pending == nil && a.run.question == nil {
			live, _ = a.run.View(a.spin, a.cfg.Cwd, a.theme, a.width, bodyHeight)
		}
		lines := transcriptLines(a.transcript, live, a.theme, a.width)
		visible, offset, follow := viewportSlice(lines, bodyHeight, a.transcriptOffset, a.transcriptFollow)
		a.transcriptOffset = offset
		a.transcriptFollow = follow
		body = strings.Join(visible, "\n")
	}

	bodyLines := []string{}
	if body != "" {
		bodyLines = strings.Split(body, "\n")
	}
	if bodyHeight > 0 {
		if len(bodyLines) > bodyHeight {
			bodyLines = bodyLines[len(bodyLines)-bodyHeight:]
		}
		for len(bodyLines) < bodyHeight {
			bodyLines = append(bodyLines, "")
		}
	} else {
		bodyLines = nil
	}

	frame := strings.Join(bodyLines, "\n")
	if frame != "" {
		frame += "\n"
	}
	frame += bottom

	v := tea.NewView(fitFrame(frame, a.width, a.height))
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.Cursor = cursor
	return v
}

func (a *App) statusBar() string {
	dot := a.theme.Success.Render("●")
	if a.run.running {
		dot = a.theme.Accent.Render("●")
	}

	modeBadge := renderPermissionModeBadge(a.cfg.PermissionMode, a.theme)
	modelText := shortModelLabel(a.cfg.Model)
	if a.details && a.cfg.Model != "" {
		modelText = a.cfg.Model
	}
	if modelText == "" {
		modelText = "no model"
	}

	cw := 0
	if a.cfg.Harness != nil {
		cw = a.cfg.Harness.ContextWindow()
	}
	var ctxWarn string
	var ctxFull string
	if cw > 0 {
		ctxFull = fmt.Sprintf("ctx %s/%s", formatTokens(a.lastInputTokens), formatTokens(cw))
		if a.lastInputTokens > 0 {
			pct := float64(a.lastInputTokens) / float64(cw)
			switch {
			case pct >= 0.85:
				ctxFull = a.theme.Danger.Render(ctxFull)
				ctxWarn = a.theme.Danger.Render(fmt.Sprintf("ctx %d%%", int(pct*100)))
			case pct >= 0.70:
				ctxFull = a.theme.Warning.Render(ctxFull)
				ctxWarn = a.theme.Warning.Render(fmt.Sprintf("ctx %d%%", int(pct*100)))
			}
		}
	} else {
		ctxFull = fmt.Sprintf("ctx %s", formatTokens(a.lastInputTokens))
	}

	parts := []string{modeBadge + " " + dot + " " + modelText}
	var optional []string

	if a.details {
		if a.cfg.Reasoning != "" && a.cfg.Reasoning != runtime.DefaultReasoning {
			optional = append(optional, "reasoning:"+string(a.cfg.Reasoning))
		}
		optional = append(optional, ctxFull)
		if a.lastTotalIn > 0 && a.lastCacheRead > 0 {
			optional = append(optional, fmt.Sprintf("cache %d%%", a.lastCacheRead*100/a.lastTotalIn))
		}
		if a.run.running {
			optional = append(optional, "Ctrl+C stop")
		} else {
			optional = append(optional, "details ON (Ctrl+O)")
		}
	} else {
		if a.cfg.Reasoning != "" && a.cfg.Reasoning != runtime.DefaultReasoning {
			optional = append(optional, "reasoning:"+string(a.cfg.Reasoning))
		}
		if ctxWarn != "" {
			optional = append(optional, ctxWarn)
		}
		if a.run.running {
			optional = append(optional, "Ctrl+O details", "Ctrl+C stop")
		} else {
			optional = append(optional, "Shift+Tab mode", "Ctrl+O details", "/ commands")
		}
	}

	maxW := contentWidth(a.width)
	joined := strings.Join(parts, " · ")
	for _, extra := range optional {
		candidate := joined + " · " + extra
		if ansi.StringWidth(candidate) <= maxW {
			joined = candidate
		}
	}
	if ansi.StringWidth(joined) > maxW {
		joined = ansi.Truncate(joined, maxW, "…")
	}
	return a.theme.StatusBar.Render(joined)
}

func (a *App) runPrompt(ctx context.Context, prompt string) (*runtime.RunResult, error) {
	h := a.cfg.Harness
	if h == nil {
		return nil, fmt.Errorf("agent is not configured")
	}
	return h.Run(ctx, axle.RunInput{
		SessionID: a.cfg.SessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(prompt)},
		Model:     a.cfg.Model,
		Reasoning: a.cfg.Reasoning,
	})
}

func (a *App) steerRun(text string) bool {
	h := a.cfg.Harness
	return h != nil && h.Steer(a.cfg.SessionID, runtime.TextBlock(text))
}

func (a *App) forkSession() (string, error) {
	h := a.cfg.Harness
	if h == nil {
		return "", fmt.Errorf("agent is not configured")
	}
	return session.Fork(context.Background(), session.ForkOptions{
		Service:         h.SessionService(),
		SourceSessionID: a.cfg.SessionID,
	})
}

func (a *App) loadHistory(sessionID string) ([]runtime.Record, error) {
	h := a.cfg.Harness
	if h == nil {
		return nil, fmt.Errorf("agent is not configured")
	}
	return session.History(context.Background(), h.SessionStore(), sessionID)
}

func (a *App) compactSession() (string, error) {
	h := a.cfg.Harness
	if h == nil {
		return "", fmt.Errorf("agent is not configured")
	}
	return session.Compact(context.Background(), session.CompactOptions{
		Service:   h.SessionService(),
		SessionID: a.cfg.SessionID,
		Model:     a.cfg.Model,
	})
}
