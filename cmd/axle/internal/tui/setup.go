package tui

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
)

const setupProbeTimeout = 12 * time.Second

// ProviderSetup holds the credentials and model chosen in the interactive setup wizard.
type ProviderSetup struct {
	ProviderID   string
	APIKey       string
	BaseURL      string
	Model        string
	DefaultModel string
}

// SetupConfig configures the interactive provider onboarding wizard.
type SetupConfig struct {
	Providers     []llmprovider.BuiltinProvider
	Configured    map[string]bool
	ConfigPath    string
	AutoTriggered bool
	Probe         func(ctx context.Context, setup ProviderSetup) ([]runtime.ModelInfo, error)
	Save          func(setup ProviderSetup) error
}

// SetupResult reports the outcome of running the interactive setup wizard.
type SetupResult struct {
	Completed    bool
	Cancelled    bool
	SavedAnyway  bool
	ProviderID   string
	DefaultModel string
}

type setupStep int

const (
	setupStepProvider setupStep = iota
	setupStepCredentials
	setupStepTesting
	setupStepModel
	setupStepError
)

type setupProbeResultMsg struct {
	Models []runtime.ModelInfo
	Err    error
}

type setupModel struct {
	cfg    SetupConfig
	theme  Theme
	width  int
	height int
	step   setupStep
	spin   spinner.Model
	result SetupResult

	providerIdx int

	// Credential form fields (fieldIdx: 0=APIKey for standard; 0=BaseURL, 1=APIKey, 2=Model for compat)
	fieldIdx    int
	apiKey      string
	baseURL     string
	compatModel string
	formErr     string

	// Live probe / model picker
	modelPicker *Picker
	probeErr    string
	errCursor   int
	saveErr     string
}

func newSetupModel(cfg SetupConfig) *setupModel {
	if len(cfg.Providers) == 0 {
		cfg.Providers = llmprovider.BuiltinProviders()
	}
	sp := spinner.New()
	sp.Spinner = spinner.MiniDot
	return &setupModel{
		cfg:    cfg,
		theme:  NewTheme(true),
		width:  80,
		height: 24,
		step:   setupStepProvider,
		spin:   sp,
	}
}

// RunSetup launches the interactive fullscreen provider onboarding wizard.
func RunSetup(cfg SetupConfig) (SetupResult, error) {
	m := newSetupModel(cfg)
	p := tea.NewProgram(m)
	final, err := p.Run()
	if err != nil {
		return SetupResult{}, err
	}
	if sm, ok := final.(*setupModel); ok {
		if sm.saveErr != "" {
			return sm.result, fmt.Errorf("%s", sm.saveErr)
		}
		return sm.result, nil
	}
	return SetupResult{}, nil
}

func (m *setupModel) Init() tea.Cmd {
	return tea.RequestBackgroundColor
}

func (m *setupModel) selectedProvider() llmprovider.BuiltinProvider {
	if len(m.cfg.Providers) == 0 {
		return llmprovider.BuiltinProvider{}
	}
	idx := min(max(m.providerIdx, 0), len(m.cfg.Providers)-1)
	return m.cfg.Providers[idx]
}

func (m *setupModel) currentSetup(defaultModel string) ProviderSetup {
	bp := m.selectedProvider()
	setup := ProviderSetup{
		ProviderID:   bp.ID,
		APIKey:       strings.TrimSpace(m.apiKey),
		BaseURL:      strings.TrimSpace(m.baseURL),
		Model:        strings.TrimSpace(m.compatModel),
		DefaultModel: strings.TrimSpace(defaultModel),
	}
	if setup.DefaultModel == "" {
		setup.DefaultModel = m.fallbackDefaultModel()
	}
	return setup
}

func (m *setupModel) fallbackDefaultModel() string {
	bp := m.selectedProvider()
	if bp.NeedsBaseURL {
		if cm := strings.TrimSpace(m.compatModel); cm != "" {
			if strings.Contains(cm, "/") {
				return cm
			}
			return bp.ID + "/" + cm
		}
	}
	if bp.DefaultModel != "" {
		return bp.ID + "/" + bp.DefaultModel
	}
	return bp.ID + "/default"
}

func (m *setupModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		m.theme = NewTheme(msg.IsDark())
		return m, nil

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case spinner.TickMsg:
		if m.step != setupStepTesting {
			return m, nil
		}
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd

	case setupProbeResultMsg:
		if m.step != setupStepTesting {
			return m, nil
		}
		if msg.Err != nil {
			m.probeErr = friendlySetupError(msg.Err)
			m.errCursor = 0
			m.step = setupStepError
			return m, nil
		}
		m.openSetupModelPicker(msg.Models)
		m.step = setupStepModel
		return m, nil

	case tea.PasteMsg:
		if m.step == setupStepCredentials {
			m.appendToActiveField(sanitizeSingleLinePaste(msg.Content))
			m.formErr = ""
		} else if m.step == setupStepModel && m.modelPicker != nil {
			m.modelPicker.Query += sanitizeSingleLinePaste(msg.Content)
			m.modelPicker.applyFilter()
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m *setupModel) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "ctrl+c" {
		m.result = SetupResult{Cancelled: true}
		return m, tea.Quit
	}

	switch m.step {
	case setupStepProvider:
		return m.handleProviderKey(msg)
	case setupStepCredentials:
		return m.handleCredentialsKey(msg)
	case setupStepTesting:
		if msg.Code == tea.KeyEsc {
			m.step = setupStepCredentials
			return m, nil
		}
		return m, nil
	case setupStepModel:
		return m.handleModelKey(msg)
	case setupStepError:
		return m.handleErrorKey(msg)
	}
	return m, nil
}

func (m *setupModel) handleProviderKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	n := len(m.cfg.Providers)
	if n == 0 {
		m.result = SetupResult{Cancelled: true}
		return m, tea.Quit
	}
	switch msg.String() {
	case "esc":
		m.result = SetupResult{Cancelled: true}
		return m, tea.Quit
	case "up", "k":
		m.providerIdx = (m.providerIdx - 1 + n) % n
	case "down", "j", "tab":
		m.providerIdx = (m.providerIdx + 1) % n
	case "enter":
		m.enterCredentialsStep()
	default:
		if len(msg.Text) == 1 && msg.Text[0] >= '1' && msg.Text[0] <= '9' {
			idx := int(msg.Text[0] - '1')
			if idx < n {
				m.providerIdx = idx
				m.enterCredentialsStep()
			}
		}
	}
	return m, nil
}

func (m *setupModel) enterCredentialsStep() {
	m.step = setupStepCredentials
	m.fieldIdx = 0
	m.apiKey = ""
	m.baseURL = ""
	m.compatModel = ""
	m.formErr = ""
}

func (m *setupModel) handleCredentialsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	bp := m.selectedProvider()
	fieldCount := 1
	if bp.NeedsBaseURL {
		fieldCount = 3
	}

	switch msg.String() {
	case "esc":
		m.step = setupStepProvider
		m.formErr = ""
		return m, nil
	case "tab", "down":
		if fieldCount > 1 {
			m.fieldIdx = (m.fieldIdx + 1) % fieldCount
			m.formErr = ""
		}
		return m, nil
	case "shift+tab", "up":
		if fieldCount > 1 {
			m.fieldIdx = (m.fieldIdx - 1 + fieldCount) % fieldCount
			m.formErr = ""
		}
		return m, nil
	case "enter":
		if bp.NeedsBaseURL {
			if m.fieldIdx == 0 && strings.TrimSpace(m.baseURL) == "" {
				m.formErr = "Enter a base URL (for example http://localhost:11434/v1)"
				return m, nil
			}
			if m.fieldIdx < fieldCount-1 {
				m.fieldIdx++
				m.formErr = ""
				return m, nil
			}
			if strings.TrimSpace(m.baseURL) == "" {
				m.fieldIdx = 0
				m.formErr = "Base URL is required"
				return m, nil
			}
			return m.startProbe()
		}
		if strings.TrimSpace(m.apiKey) == "" {
			m.formErr = fmt.Sprintf("Paste your %s API key to continue", bp.Label)
			return m, nil
		}
		return m.startProbe()
	case "backspace":
		m.backspaceActiveField()
		m.formErr = ""
		return m, nil
	case "ctrl+u":
		m.clearActiveField()
		m.formErr = ""
		return m, nil
	default:
		if msg.Text != "" {
			m.appendToActiveField(sanitizeSingleLinePaste(msg.Text))
			m.formErr = ""
		}
		return m, nil
	}
}

func (m *setupModel) startProbe() (tea.Model, tea.Cmd) {
	setup := m.currentSetup("")
	if m.cfg.Probe == nil {
		m.openSetupModelPicker(nil)
		m.step = setupStepModel
		return m, nil
	}
	m.step = setupStepTesting
	m.probeErr = ""
	probeFn := m.cfg.Probe
	return m, tea.Batch(m.spin.Tick, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), setupProbeTimeout)
		defer cancel()
		models, err := probeFn(ctx, setup)
		return setupProbeResultMsg{Models: models, Err: err}
	})
}

func (m *setupModel) openSetupModelPicker(models []runtime.ModelInfo) {
	bp := m.selectedProvider()
	preferred := m.fallbackDefaultModel()

	items := make([]PickerItem, 0, len(models)+1)
	seen := map[string]bool{}
	for _, info := range models {
		id := strings.TrimSpace(info.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var tags []string
		if info.ContextWindow > 0 {
			tags = append(tags, formatTokens(info.ContextWindow))
		}
		if info.Vision {
			tags = append(tags, "vision")
		}
		if info.Reasoning {
			tags = append(tags, "reasoning")
		}
		items = append(items, PickerItem{
			ID:      id,
			Title:   id,
			Meta:    strings.Join(tags, " · "),
			Current: id == preferred,
			Payload: info,
		})
	}

	if len(items) == 0 && preferred != "" {
		items = append(items, PickerItem{
			ID:      preferred,
			Title:   preferred,
			Meta:    "default",
			Current: true,
		})
	} else if bp.NeedsBaseURL && strings.TrimSpace(m.compatModel) != "" && !seen[preferred] {
		items = append([]PickerItem{{
			ID:      preferred,
			Title:   preferred,
			Meta:    "specified",
			Current: true,
		}}, items...)
	}

	title := fmt.Sprintf("Choose Default Model · %s", bp.Label)
	m.modelPicker = NewPicker(PickerModel, title, items)
}

func (m *setupModel) handleModelKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.modelPicker == nil {
		return m.finishSave(m.fallbackDefaultModel(), false)
	}
	if msg.Code == tea.KeyEsc {
		m.modelPicker = nil
		m.step = setupStepCredentials
		return m, nil
	}
	chosen, closed := m.modelPicker.Update(msg)
	if closed {
		if chosen != nil {
			return m.finishSave(chosen.ID, false)
		}
		m.modelPicker = nil
		m.step = setupStepCredentials
	}
	return m, nil
}

func (m *setupModel) handleErrorKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.step = setupStepCredentials
		return m, nil
	case "up", "k":
		m.errCursor = (m.errCursor - 1 + 3) % 3
	case "down", "j", "tab":
		m.errCursor = (m.errCursor + 1) % 3
	case "1":
		m.step = setupStepCredentials
	case "2":
		return m.finishSave(m.fallbackDefaultModel(), true)
	case "3":
		m.result = SetupResult{Cancelled: true}
		return m, tea.Quit
	case "enter":
		switch m.errCursor {
		case 0:
			m.step = setupStepCredentials
		case 1:
			return m.finishSave(m.fallbackDefaultModel(), true)
		default:
			m.result = SetupResult{Cancelled: true}
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *setupModel) finishSave(defaultModel string, savedAnyway bool) (tea.Model, tea.Cmd) {
	setup := m.currentSetup(defaultModel)
	if m.cfg.Save != nil {
		if err := m.cfg.Save(setup); err != nil {
			m.saveErr = err.Error()
			return m, tea.Quit
		}
	}
	m.result = SetupResult{
		Completed:    true,
		SavedAnyway:  savedAnyway,
		ProviderID:   setup.ProviderID,
		DefaultModel: setup.DefaultModel,
	}
	return m, tea.Quit
}

func (m *setupModel) activeFieldPtr() *string {
	bp := m.selectedProvider()
	if !bp.NeedsBaseURL {
		return &m.apiKey
	}
	switch m.fieldIdx {
	case 0:
		return &m.baseURL
	case 1:
		return &m.apiKey
	default:
		return &m.compatModel
	}
}

func (m *setupModel) appendToActiveField(s string) {
	if s == "" {
		return
	}
	ptr := m.activeFieldPtr()
	*ptr += s
}

func (m *setupModel) backspaceActiveField() {
	ptr := m.activeFieldPtr()
	*ptr = popLastRune(*ptr)
}

func (m *setupModel) clearActiveField() {
	ptr := m.activeFieldPtr()
	*ptr = ""
}

func (m *setupModel) View() tea.View {
	boxW := cappedBoxWidth(m.width, 78)
	innerW := max(boxW-4, 1)

	var body strings.Builder
	var cursor *tea.Cursor

	stepNum := 1
	switch m.step {
	case setupStepCredentials:
		stepNum = 2
	case setupStepTesting, setupStepModel, setupStepError:
		stepNum = 3
	}

	headerLeft := m.theme.Bold.Render("axle") + " " + m.theme.Muted.Render("· Setup")
	headerRight := m.theme.Muted.Render(fmt.Sprintf("Step %d of 3", stepNum))
	headerWidth := ansi.StringWidth(headerLeft) + ansi.StringWidth(headerRight)
	if headerWidth+2 <= innerW {
		body.WriteString(headerLeft + strings.Repeat(" ", innerW-headerWidth) + headerRight + "\n\n")
	} else {
		body.WriteString(ansi.Truncate(headerLeft, innerW, "…") + "\n\n")
	}

	switch m.step {
	case setupStepProvider:
		title := "Configure an AI provider"
		if m.cfg.AutoTriggered {
			title = "Welcome to axle — connect an AI provider"
		}
		body.WriteString(m.theme.Heading.Render(title) + "\n")
		subtitle := "Pick one to get started. Credentials stay local in your config file."
		if p := strings.TrimSpace(m.cfg.ConfigPath); p != "" {
			subtitle = "Pick one to get started. Saved locally in " + ShortenHome(p) + "."
		}
		body.WriteString(m.theme.Muted.Render(truncateDisplay(subtitle, innerW)) + "\n\n")

		for i, bp := range m.cfg.Providers {
			prefix := "  "
			label := fmt.Sprintf("%d. %s", i+1, bp.Label)
			if i == m.providerIdx {
				prefix = m.theme.Accent.Render("▸ ")
				label = m.theme.PickerActive.Render(label)
			}
			desc := providerDescription(bp.ID)
			badge := ""
			if m.cfg.Configured[bp.ID] {
				badge = " " + m.theme.Success.Render("● configured")
			}
			line := fmt.Sprintf("%s%-24s %s%s", prefix, label, m.theme.Muted.Render(desc), badge)
			body.WriteString(ansi.Truncate(line, innerW, "…") + "\n")
		}
		body.WriteString("\n" + m.theme.Muted.Render("↑/↓ or 1-6 select · Enter continue · Esc cancel"))

	case setupStepCredentials:
		bp := m.selectedProvider()
		body.WriteString(m.theme.Heading.Render("Connect "+bp.Label) + "\n")
		if bp.APIKeyEnv != "" && !bp.NeedsBaseURL {
			body.WriteString(m.theme.Muted.Render("Tip: you can also use "+bp.APIKeyEnv+" in your shell.") + "\n")
		} else if bp.NeedsBaseURL {
			body.WriteString(m.theme.Muted.Render("Works with Ollama, vLLM, LiteLLM, or any OpenAI-compatible server.") + "\n")
		}
		body.WriteByte('\n')

		if !bp.NeedsBaseURL {
			masked := maskInputRunes(m.apiKey)
			prompt := "API key: "
			cursorY := strings.Count(body.String(), "\n") + 1
			cursorX := 2 + ansi.StringWidth(prompt) + ansi.StringWidth(masked)
			cursor = tea.NewCursor(cursorX, cursorY)
			cursor.Shape = tea.CursorBar
			cursor.Blink = true

			val := masked
			if val == "" {
				val = m.theme.Muted.Render("paste your key here…")
			}
			body.WriteString(m.theme.Accent.Render(prompt) + val + "\n")
		} else {
			fields := []struct {
				label       string
				value       string
				placeholder string
				masked      bool
			}{
				{"Base URL", m.baseURL, "http://localhost:11434/v1", false},
				{"API key ", m.apiKey, "optional (blank for local Ollama)", true},
				{"Model   ", m.compatModel, "optional (auto-detect or e.g. llama3.2)", false},
			}
			for i, f := range fields {
				prefix := "  "
				labelStyle := m.theme.Muted
				if i == m.fieldIdx {
					prefix = m.theme.Accent.Render("▸ ")
					labelStyle = m.theme.Accent
				}
				display := f.value
				if f.masked {
					display = maskInputRunes(display)
				}
				if i == m.fieldIdx {
					cursorY := strings.Count(body.String(), "\n") + 1
					cursorX := 2 + ansi.StringWidth("▸ "+f.label+": ") + ansi.StringWidth(display)
					cursor = tea.NewCursor(cursorX, cursorY)
					cursor.Shape = tea.CursorBar
					cursor.Blink = true
				}
				shown := display
				if shown == "" {
					shown = m.theme.Muted.Render(f.placeholder)
				}
				body.WriteString(fmt.Sprintf("%s%s %s\n", prefix, labelStyle.Render(f.label+":"), shown))
			}
		}

		if m.formErr != "" {
			body.WriteString("\n" + m.theme.Danger.Render("✗ "+m.formErr) + "\n")
		}
		hint := "Enter verify & continue · Esc back"
		if bp.NeedsBaseURL {
			hint = "Tab/↑/↓ next field · Enter continue · Esc back"
		}
		body.WriteString("\n" + m.theme.Muted.Render(hint))

	case setupStepTesting:
		bp := m.selectedProvider()
		body.WriteString(fmt.Sprintf("%s %s\n\n", m.theme.Accent.Render(m.spin.View()), m.theme.Bold.Render("Testing connection to "+bp.Label+"…")))
		body.WriteString(m.theme.Muted.Render("Fetching available models · Esc to go back"))

	case setupStepModel:
		bp := m.selectedProvider()
		count := 0
		if m.modelPicker != nil {
			count = len(m.modelPicker.Items)
		}
		body.WriteString(m.theme.Success.Render("✓ Connected to "+bp.Label) + m.theme.Muted.Render(fmt.Sprintf(" · %d model(s) ready", count)) + "\n\n")
		if m.modelPicker != nil {
			pickerTop := strings.Count(body.String(), "\n") + 1
			body.WriteString(m.modelPicker.View(m.theme, boxW-4, max(m.height-6, 10)))
			if c := m.modelPicker.CursorPos(); c != nil {
				c.Position.X += 4
				c.Position.Y += pickerTop + 1
				cursor = c
			}
		}

	case setupStepError:
		bp := m.selectedProvider()
		body.WriteString(m.theme.Danger.Render("✗ Could not connect to "+bp.Label) + "\n")
		for _, ln := range wrapLines(m.probeErr, max(innerW-2, 1), 3) {
			body.WriteString("  " + m.theme.Muted.Render(ln) + "\n")
		}
		body.WriteByte('\n')
		options := []string{
			"1. Edit credentials and try again",
			fmt.Sprintf("2. Save anyway with default model (%s)", m.fallbackDefaultModel()),
			"3. Cancel setup",
		}
		for i, opt := range options {
			prefix := "  "
			rendered := opt
			if i == m.errCursor {
				prefix = m.theme.Accent.Render("▸ ")
				rendered = m.theme.PickerActive.Render(opt)
			}
			body.WriteString(prefix + rendered + "\n")
		}
		body.WriteString("\n" + m.theme.Muted.Render("↑/↓ or 1-3 select · Enter confirm · Esc back"))
	}

	v := tea.NewView(fitFrame(m.theme.PickerBox.Width(boxW).Render(body.String()), m.width, m.height))
	v.AltScreen = true
	v.Cursor = cursor
	return v
}

func providerDescription(id string) string {
	switch id {
	case "deepseek":
		return "Fast & affordable"
	case "anthropic":
		return "Claude models"
	case "openai":
		return "GPT & reasoning"
	case "gemini":
		return "Long context & multimodal"
	case "opencode-go":
		return "Multi-model gateway"
	case "compat":
		return "Ollama, vLLM, or custom URL"
	default:
		return "AI provider"
	}
}

func maskInputRunes(s string) string {
	n := utf8.RuneCountInString(s)
	if n == 0 {
		return ""
	}
	if n <= 32 {
		return strings.Repeat("•", n)
	}
	return strings.Repeat("•", 32) + fmt.Sprintf(" (+%d)", n-32)
}

func sanitizeSingleLinePaste(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return strings.TrimSpace(s)
}

func friendlySetupError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "401") || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "invalid api key") || strings.Contains(lower, "authentication"):
		return "Authentication failed — check that your API key is valid and active."
	case strings.Contains(lower, "403") || strings.Contains(lower, "forbidden"):
		return "Access denied (403) — check key permissions or account billing."
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timeout"):
		return "Connection timed out — check your network or endpoint URL."
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host"):
		return "Could not reach endpoint — verify the server is running and the URL is correct."
	default:
		return truncateDisplay(msg, 140)
	}
}
