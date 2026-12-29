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
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
)

type Config struct {
	Agent           *runtime.Agent
	Harness         *axle.Harness
	Models          host.ModelCatalog
	Sessions        host.SessionCatalog
	MCP             host.MCPInspector
	Skills          []runtime.SkillSource
	Bridge          *Bridge
	ContextRecorder *observe.ContextRecorder
	Cwd             string
	NoWorkspace     bool
	SessionID       string
	Model           string
	Reasoning       runtime.ReasoningEffort
	PermissionMode  string
	StartupNotices  []string
	OnModelChange   func(model string) error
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

	cachedModels    []runtime.ModelInfo
	lastInputTokens int
	lastCacheRead   int
	lastTotalIn     int
	lastCtrlC       time.Time
	cursorNonce     bool
}

func NewApp(cfg Config) *App {
	if cfg.SessionID == "" {
		cfg.SessionID = uuid.NewString()
	}
	cfg.Reasoning = runtime.NormalizeReasoningEffort(cfg.Reasoning)
	th := DefaultTheme()
	sp := spinner.New()
	sp.Spinner = spinner.MiniDot

	return &App{
		cfg:      cfg,
		theme:    th,
		width:    80,
		height:   24,
		composer: newComposer(th),
		run:      newRunView(),
		spin:     sp,
	}
}

func Run(cfg Config) error {
	app := NewApp(cfg)
	fmt.Println(app.banner())
	for _, note := range cfg.StartupNotices {
		if strings.TrimSpace(note) != "" {
			fmt.Println(app.theme.Warning.Render("· " + note))
		}
	}
	if cfg.MCP != nil {
		for _, st := range cfg.MCP.FailedStatuses() {
			fmt.Println(app.theme.Warning.Render(fmt.Sprintf("· MCP %s offline: %s", st.Name, truncateDisplay(st.Error, 96))))
		}
	}
	p := tea.NewProgram(app)
	if cfg.Bridge != nil {
		cfg.Bridge.Attach(p)
	}
	_, err := p.Run()
	return err
}

func (a *App) Init() tea.Cmd {
	return tea.Batch(
		a.spin.Tick,
		tea.RequestBackgroundColor,
		a.fetchModelsCmd(false),
		a.loadHistoryCmd(a.cfg.SessionID, ""),
	)
}

func (a *App) banner() string {
	loc := ShortenHome(a.cfg.Cwd)
	if a.cfg.NoWorkspace {
		loc = "no workspace"
	} else if loc == "" {
		loc = "temp workspace"
	}
	return fmt.Sprintf("%s  %s  %s",
		a.theme.Bold.Render("axle"),
		a.theme.Muted.Render(loc),
		a.theme.Badge.Render(strings.ToUpper(a.cfg.PermissionMode)),
	)
}

// println prints above the inline view and schedules a follow-up frame so Bubble Tea v2
// restores the hardware cursor from (0,0) back into the focused input box.
func (a *App) println(s string) tea.Cmd {
	return tea.Sequence(
		tea.Println(s),
		tea.Tick(25*time.Millisecond, func(time.Time) tea.Msg { return cursorSyncMsg{} }),
	)
}

func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case cursorSyncMsg:
		// Break Bubble Tea v2's viewEquals fast-path so flushLocked runs MoveTo after insertAbove.
		a.cursorNonce = !a.cursorNonce
		return a, nil

	case tea.BackgroundColorMsg:
		a.theme = NewTheme(msg.IsDark())
		a.composer.SetTheme(a.theme)
		return a, nil

	case tea.WindowSizeMsg:
		a.width, a.height = msg.Width, msg.Height
		a.composer.SetWidth(msg.Width)
		return a, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		a.spin, cmd = a.spin.Update(msg)
		return a, cmd

	case modelsLoadedMsg:
		if msg.Err == nil && len(msg.Models) > 0 {
			a.cachedModels = msg.Models
			if a.cfg.Agent != nil && a.cfg.Model != "" {
				for _, m := range msg.Models {
					if m.ID == a.cfg.Model && m.ContextWindow > 0 {
						a.cfg.Agent.SetContextWindow(m.ContextWindow)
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
		out := formatHistory(msg.Records, a.theme, a.width)
		if msg.Announce != "" {
			if out != "" {
				out = msg.Announce + "\n" + out
			} else {
				out = msg.Announce
			}
		}
		if out == "" {
			return a, nil
		}
		return a, a.println(out)

	case compactDoneMsg:
		if msg.Err != nil {
			return a, a.println(a.theme.Danger.Render("· compact failed: " + msg.Err.Error()))
		}
		return a, a.println(a.theme.Muted.Render("· context compacted"))

	case approvalReqMsg:
		flushed := a.run.FlushPendingReadOnly(a.theme, a.width)
		a.run.EnqueueApproval(msg)
		a.composer.Blur()
		if flushed != "" {
			return a, a.println(flushed)
		}
		return a, nil

	case questionReqMsg:
		flushed := a.run.FlushPendingReadOnly(a.theme, a.width)
		a.run.StartQuestion(msg)
		a.composer.Blur()
		if flushed != "" {
			return a, a.println(flushed)
		}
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
		if line := a.run.ApplyEvent(msg.Event, a.cfg.Cwd, a.theme, a.width); line != "" {
			return a, a.println(line)
		}
		return a, nil

	case runDoneMsg:
		if msg.Err == nil && msg.Result != nil && msg.Result.TotalUsage.Total() > 0 {
			a.lastInputTokens = msg.Result.LastInputTokens
			a.lastCacheRead = msg.Result.TotalUsage.CacheReadTokens
			a.lastTotalIn = msg.Result.TotalUsage.InputTokens
		}
		out := a.run.Finish(msg.Result, msg.Err, a.theme, a.width)
		a.composer.SetRunning(false)
		a.composer.SetPlaceholder("Message axle…")
		if a.picker == nil {
			a.composer.Focus()
		}
		if out == "" {
			return a, nil
		}
		return a, a.println(out)

	case tea.KeyPressMsg:
		return a.handleKey(msg)
	}

	if a.picker == nil && a.run.pending == nil && a.run.question == nil {
		return a, a.composer.UpdateNonKey(msg)
	}
	return a, nil
}

func (a *App) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if handled, audit := a.run.HandleApprovalKey(msg, a.cfg.Cwd, a.theme, a.width); handled {
		if a.run.pending == nil && a.run.question == nil {
			a.composer.Focus()
		}
		if audit != "" {
			return a, a.println(audit)
		}
		return a, nil
	}

	if handled, audit := a.run.HandleQuestionKey(msg, a.theme, a.width); handled {
		if a.run.pending == nil && a.run.question == nil {
			a.composer.Focus()
		}
		if audit != "" {
			return a, a.println(audit)
		}
		return a, nil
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
			return a, nil
		}
		if time.Since(a.lastCtrlC) < 2*time.Second {
			return a, tea.Quit
		}
		a.lastCtrlC = time.Now()
		return a, a.println(a.theme.Muted.Render("· press Ctrl+C again to quit"))
	}

	if a.run.running {
		submitted, cmd := a.composer.HandleKey(msg)
		if submitted != "" {
			fields := strings.Fields(submitted)
			if len(fields) == 1 && (fields[0] == "/help" || fields[0] == "/permissions") {
				return a, a.handleSlash(submitted)
			}
			if len(fields) > 0 && fields[0] == "/context" {
				return a, a.handleSlash(submitted)
			}
			if len(fields) > 0 && isKnownSlashCommand(fields[0]) && fields[0] != "/help" {
				return a, a.println(a.theme.Warning.Render("· slash commands are disabled mid-run (press Ctrl+C to stop first)"))
			}
			if a.steerRun(submitted) {
				return a, a.println(a.theme.Accent.Render("  ↳ steer: ") + submitted)
			}
			return a, a.println(a.theme.Warning.Render("  · run is finishing; message not queued"))
		}
		return a, cmd
	}
	submitted, cmd := a.composer.HandleKey(msg)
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
	case "/exit", "/quit":
		return tea.Quit
	case "/clear":
		return tea.ClearScreen
	case "/help":
		var sb strings.Builder
		sb.WriteString(a.theme.Bold.Render("Commands") + "\n")
		for _, c := range slashCommands {
			fmt.Fprintf(&sb, "  %-14s %s\n", a.theme.Accent.Render(c.Name), a.theme.Muted.Render(c.Desc))
		}
		return a.println(strings.TrimRight(sb.String(), "\n"))
	case "/new":
		a.cfg.SessionID = uuid.NewString()
		a.resetUsageStats()
		return a.println(a.theme.Muted.Render("· new session → " + a.cfg.SessionID[:8]))
	case "/model":
		if len(fields) >= 2 {
			return a.switchModel(fields[1], 0)
		}
		if len(a.cachedModels) > 0 {
			return a.openModelPicker()
		}
		return a.fetchModelsCmd(true)
	case "/skills":
		return a.handleSkillsSlash(fields[1:])
	case "/mcp":
		return a.handleMCPSlash(fields[1:])
	case "/resume":
		return a.fetchSessionsCmd(true)
	case "/fork":
		return a.handleForkSlash(fields[1:])
	case "/rename":
		return a.handleRenameSlash(fields[1:])
	case "/permissions":
		return a.handlePermissionsSlash(fields[1:])
	case "/context":
		return a.handleContextSlash(fields[1:])
	case "/compact":
		return a.compactCmd()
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
	if a.cfg.Agent == nil {
		return a.println(a.theme.Muted.Render("· no skills configured"))
	}
	list := a.cfg.Agent.Skills(context.Background())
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

func (a *App) renderSkillCard(sk runtime.SkillMeta) string {
	var sb strings.Builder
	sb.WriteString(a.theme.Accent.Bold(true).Render(sk.Name) + "\n")
	for _, line := range wrapLines(strings.Join(strings.Fields(sk.Description), " "), min(max(a.width-6, 40), 84), 4) {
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

func (a *App) handleForkSlash(args []string) tea.Cmd {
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

func (a *App) handleRenameSlash(args []string) tea.Cmd {
	title := strings.TrimSpace(strings.Join(args, " "))
	if title == "" {
		return a.println(a.theme.Warning.Render("· usage: /rename <title>"))
	}
	if a.cfg.Sessions == nil {
		return a.println(a.theme.Warning.Render("· session persistence is disabled"))
	}
	if err := a.cfg.Sessions.Rename(context.Background(), a.cfg.SessionID, title); err != nil {
		return a.println(a.theme.Warning.Render("· rename failed: " + err.Error()))
	}
	return a.println(a.theme.Muted.Render("· session renamed → " + title))
}

func (a *App) handlePermissionsSlash(args []string) tea.Cmd {
	if a.cfg.Bridge == nil {
		return a.println(a.theme.Muted.Render("· permission bridge is not active"))
	}
	if len(args) > 0 {
		return a.println(a.theme.Warning.Render("· usage: /permissions (edit .axle/permissions.json or ~/.config/axle/permissions.json to customize rules)"))
	}
	cfgPath, saved, sess := a.cfg.Bridge.PermissionSummary()
	var sb strings.Builder
	sb.WriteString(a.theme.Bold.Render("Active Permissions") + "\n")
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

func (a *App) handleContextSlash(args []string) tea.Cmd {
	if a.cfg.ContextRecorder == nil {
		return a.println(a.theme.Muted.Render("· context recorder is not active"))
	}
	req, step, prevHash, ok := a.cfg.ContextRecorder.Last()
	if !ok {
		return a.println(a.theme.Muted.Render("· no model request recorded yet (send a message first)"))
	}

	if len(args) > 0 {
		if strings.ToLower(args[0]) != "dump" {
			return a.println(a.theme.Warning.Render("· usage: /context or /context dump [path]"))
		}
		outPath := ""
		if len(args) >= 2 {
			outPath = strings.TrimSpace(strings.Join(args[1:], " "))
		}
		if outPath == "" {
			sid := req.SessionID
			if len(sid) > 8 {
				sid = sid[:8]
			}
			if sid == "" {
				sid = "session"
			}
			outPath = filepath.Join(os.TempDir(), fmt.Sprintf("axle-context-%s-step%d.md", sid, step))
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
		content := observe.FormatRequest(req, observe.FormatOptions{
			Step:           step,
			PrevPrefixHash: prevHash,
			Full:           true,
		})
		if err := os.WriteFile(outPath, []byte(content), 0o600); err != nil {
			return a.println(a.theme.Danger.Render("· context dump failed: " + err.Error()))
		}
		return a.println(a.theme.Success.Render("· context dumped → ") + ShortenHome(outPath))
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
	if a.cfg.Agent != nil {
		cw = a.cfg.Agent.ContextWindow()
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
	sb.WriteString(a.theme.Muted.Render("  tip:      run /context dump [path] to save the full assembled prompt"))
	return a.println(sb.String())
}

func (a *App) startRun(prompt string) tea.Cmd {
	runCtx, cancel := context.WithCancel(context.Background())
	a.run.Start(cancel)
	a.composer.SetRunning(true)
	a.composer.SetPlaceholder("Type to steer mid-run… (Enter sends immediately)")

	userEcho := "\n" + renderUserBar(prompt, a.theme, a.width) + "\n"
	runCmd := func() tea.Msg {
		res, err := a.runPrompt(runCtx, prompt)
		return runDoneMsg{Result: res, Err: err}
	}
	return tea.Batch(tea.Println(userEcho), runCmd)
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

func (a *App) openSessionPicker(sessions []session.SessionInfo) {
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
	case PickerSession:
		a.cfg.SessionID = item.ID
		a.resetUsageStats()
		return a.loadHistoryCmd(item.ID, a.theme.Muted.Render("· session → "+item.Title))
	case PickerReasoning:
		a.cfg.Reasoning = runtime.ReasoningEffort(item.ID)
		return a.println(a.theme.Muted.Render("· reasoning → " + item.ID))
	case PickerSkill:
		a.composer.SetValue("Use the " + item.ID + " skill to ")
		hint := "· skill → " + item.ID
		if sk, ok := item.Payload.(runtime.SkillMeta); ok && sk.Path != "" {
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
	if contextWindow > 0 && a.cfg.Agent != nil {
		a.cfg.Agent.SetContextWindow(contextWindow)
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

func formatHistory(records []runtime.Record, th Theme, width int) string {
	var blocks []string
	for _, rec := range records {
		if rec.Kind == runtime.RecordCompact && rec.Summary != "" {
			blocks = append(blocks, th.Muted.Render("✦ "+rec.Summary))
			continue
		}
		if rec.Kind != runtime.RecordMessage || rec.Message == nil {
			continue
		}
		switch rec.Message.Role {
		case runtime.RoleUser:
			if text := rec.Message.Text(); text != "" {
				blocks = append(blocks, renderUserBar(text, th, width))
			}
		case runtime.RoleAssistant:
			if text := rec.Message.Text(); text != "" {
				blocks = append(blocks, RenderMarkdown(text, th, width))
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
				blocks = append(blocks, mark+b.ToolResult.Name)
			}
		}
	}
	return strings.Join(blocks, "\n\n")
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
	var sections []string
	var cursor *tea.Cursor

	prefixRows := func() int {
		rows := 0
		for _, s := range sections {
			rows += strings.Count(s, "\n") + 1
		}
		return rows
	}

	if live, liveCur := a.run.View(a.spin, a.cfg.Cwd, a.theme, a.width, a.height); live != "" {
		top := prefixRows()
		sections = append(sections, live)
		if liveCur != nil {
			liveCur.Position.Y += top
			cursor = liveCur
		}
	}

	if a.picker != nil {
		top := prefixRows()
		sections = append(sections, a.picker.View(a.theme, a.width))
		if c := a.picker.CursorPos(); c != nil {
			c.Position.X += 2
			c.Position.Y += top + 1
			cursor = c
		}
	} else if a.run.pending == nil && a.run.question == nil {
		top := prefixRows()
		viewStr, c := a.composer.View(a.theme, a.width)
		sections = append(sections, viewStr)
		if c != nil {
			c.Position.Y += top
			cursor = c
		}
	}

	sections = append(sections, a.statusBar())
	v := tea.NewView(strings.Join(sections, "\n"))
	v.Cursor = cursor
	return v
}

func (a *App) statusBar() string {
	dot := a.theme.Success.Render("●")
	if a.run.running {
		dot = a.theme.Accent.Render("●")
	}
	cw := 0
	if a.cfg.Agent != nil {
		cw = a.cfg.Agent.ContextWindow()
	}
	ctxStr := fmt.Sprintf("ctx %s", formatTokens(a.lastInputTokens))
	if cw > 0 {
		ctxStr = fmt.Sprintf("ctx %s/%s", formatTokens(a.lastInputTokens), formatTokens(cw))
		if a.lastInputTokens > 0 {
			pct := float64(a.lastInputTokens) / float64(cw)
			switch {
			case pct >= 0.85:
				ctxStr = a.theme.Danger.Render(ctxStr)
			case pct >= 0.70:
				ctxStr = a.theme.Warning.Render(ctxStr)
			}
		}
	}
	parts := []string{dot + " " + a.cfg.Model}
	if a.cfg.Reasoning != "" && a.cfg.Reasoning != runtime.DefaultReasoning {
		parts = append(parts, "reasoning:"+string(a.cfg.Reasoning))
	}
	parts = append(parts, ctxStr)

	var optional []string
	if a.lastTotalIn > 0 && a.lastCacheRead > 0 {
		optional = append(optional, fmt.Sprintf("cache %d%%", a.lastCacheRead*100/a.lastTotalIn))
	}
	if a.run.running {
		optional = append(optional, "Ctrl+C stop")
	} else {
		optional = append(optional, "/ commands")
	}

	// Keep the status bar strictly single-line within terminal width so inline view height never jitters.
	maxW := max(a.width-1, 24)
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
	bar := a.theme.StatusBar.Render(joined)
	if a.cursorNonce {
		bar += " "
	}
	return bar
}

func (a *App) boundSession() *axle.Session {
	if a.cfg.Harness == nil {
		return nil
	}
	id := strings.TrimSpace(a.cfg.SessionID)
	if id == "" {
		return nil
	}
	return a.cfg.Harness.Session(id)
}

func (a *App) runPrompt(ctx context.Context, prompt string) (*runtime.RunResult, error) {
	in := runtime.RunInput{
		SessionID: a.cfg.SessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock(prompt)},
		Model:     a.cfg.Model,
		Reasoning: a.cfg.Reasoning,
	}
	if sess := a.boundSession(); sess != nil {
		return sess.Run(ctx, in)
	}
	if a.cfg.Agent == nil {
		return nil, fmt.Errorf("agent is not configured")
	}
	return a.cfg.Agent.Run(ctx, in)
}

func (a *App) steerRun(text string) bool {
	if sess := a.boundSession(); sess != nil {
		return sess.Steer(runtime.TextBlock(text))
	}
	return a.cfg.Agent != nil && a.cfg.Agent.Steer(a.cfg.SessionID, runtime.TextBlock(text))
}

func (a *App) forkSession() (string, error) {
	if sess := a.boundSession(); sess != nil {
		forked, err := sess.Fork(context.Background(), "", "")
		if err != nil {
			return "", err
		}
		return forked.ID(), nil
	}
	if a.cfg.Agent == nil {
		return "", fmt.Errorf("agent is not configured")
	}
	return a.cfg.Agent.Fork(context.Background(), a.cfg.SessionID, "", "")
}

func (a *App) loadHistory(sessionID string) ([]runtime.Record, error) {
	if a.cfg.Harness != nil {
		return a.cfg.Harness.Session(sessionID).History(context.Background())
	}
	if a.cfg.Agent == nil {
		return nil, fmt.Errorf("agent is not configured")
	}
	return a.cfg.Agent.History(context.Background(), sessionID)
}

func (a *App) compactSession() (string, error) {
	if sess := a.boundSession(); sess != nil {
		return sess.Compact(context.Background(), a.cfg.Model)
	}
	if a.cfg.Agent == nil {
		return "", fmt.Errorf("agent is not configured")
	}
	return a.cfg.Agent.Compact(context.Background(), a.cfg.SessionID, a.cfg.Model)
}
