package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/llmprovider"
	"github.com/skoowoo/axle/runtime"
)

func runSetupCmd(m *setupModel, cmd tea.Cmd) *setupModel {
	if cmd == nil {
		return m
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			if sub == nil {
				continue
			}
			next, _ := m.Update(sub())
			m = next.(*setupModel)
		}
		return m
	}
	next, _ := m.Update(msg)
	return next.(*setupModel)
}

func TestSetupWizardHappyPathAndPaste(t *testing.T) {
	var saved ProviderSetup
	m := newSetupModel(SetupConfig{
		Providers:     llmprovider.BuiltinProviders(),
		ConfigPath:    "/tmp/axle-test/config.toml",
		AutoTriggered: true,
		Probe: func(_ context.Context, setup ProviderSetup) ([]runtime.ModelInfo, error) {
			if setup.ProviderID != "deepseek" || setup.APIKey != "sk-pasted-key" {
				t.Fatalf("unexpected probe setup: %+v", setup)
			}
			return []runtime.ModelInfo{
				{ID: "deepseek/deepseek-chat", ContextWindow: 128_000},
				{ID: "deepseek/deepseek-flash", ContextWindow: 1_000_000, Vision: true, Reasoning: true},
			}, nil
		},
		Save: func(setup ProviderSetup) error {
			saved = setup
			return nil
		},
	})

	// Step 1: Welcome header shows config path and choose DeepSeek (index 0).
	view1 := ansi.Strip(m.View().Content)
	if !strings.Contains(view1, "Welcome to axle") || !strings.Contains(view1, "DeepSeek") || !strings.Contains(view1, "/tmp/axle-test/config.toml") {
		t.Fatalf("unexpected provider step view:\n%s", view1)
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	if m.step != setupStepCredentials {
		t.Fatalf("expected credentials step, got %v", m.step)
	}

	// Step 2: Paste API key via bracketed paste (with trailing newline) and submit.
	next, _ = m.Update(tea.PasteMsg{Content: "  sk-pasted-key\n"})
	m = next.(*setupModel)
	if m.apiKey != "sk-pasted-key" {
		t.Fatalf("apiKey = %q, want sk-pasted-key", m.apiKey)
	}
	next, probeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	if m.step != setupStepTesting || probeCmd == nil {
		t.Fatalf("expected testing step with probe command, got step=%v cmd=%v", m.step, probeCmd)
	}

	// Step 3: Probe succeeds -> default model deepseek/deepseek-flash is pre-selected.
	m = runSetupCmd(m, probeCmd)
	if m.step != setupStepModel || m.modelPicker == nil {
		t.Fatalf("expected model picker step, got step=%v picker=%v", m.step, m.modelPicker)
	}
	if chosen := m.modelPicker.Filtered[m.modelPicker.Cursor]; chosen.ID != "deepseek/deepseek-flash" {
		t.Fatalf("expected default model pre-selected, got %q", chosen.ID)
	}

	// Confirm model -> saves and completes.
	next, quitCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	if !m.result.Completed || quitCmd == nil {
		t.Fatalf("expected completed setup with quit cmd, got result=%+v", m.result)
	}
	if saved.ProviderID != "deepseek" || saved.APIKey != "sk-pasted-key" || saved.DefaultModel != "deepseek/deepseek-flash" {
		t.Fatalf("unexpected saved setup: %+v", saved)
	}
}

func TestSetupWizardCompatFlow(t *testing.T) {
	var saved ProviderSetup
	providers := llmprovider.BuiltinProviders()
	compatIdx := -1
	for i, bp := range providers {
		if bp.ID == "compat" {
			compatIdx = i
			break
		}
	}
	if compatIdx < 0 {
		t.Fatal("compat provider missing from BuiltinProviders")
	}

	m := newSetupModel(SetupConfig{
		Providers: providers,
		Probe: func(_ context.Context, setup ProviderSetup) ([]runtime.ModelInfo, error) {
			if setup.ProviderID != "compat" || setup.BaseURL != "http://localhost:11434/v1" || setup.Model != "llama3.2" {
				t.Fatalf("unexpected compat probe setup: %+v", setup)
			}
			return []runtime.ModelInfo{{ID: "compat/llama3.2"}}, nil
		},
		Save: func(setup ProviderSetup) error {
			saved = setup
			return nil
		},
	})
	m.providerIdx = compatIdx
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)

	// Empty Base URL rejected with friendly message.
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	if m.formErr == "" || m.step != setupStepCredentials {
		t.Fatalf("expected validation error for empty Base URL")
	}

	// Fill Base URL -> Enter -> skip optional API key -> Enter -> Model -> Enter.
	next, _ = m.Update(tea.PasteMsg{Content: "http://localhost:11434/v1"})
	m = next.(*setupModel)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	next, _ = m.Update(tea.PasteMsg{Content: "llama3.2"})
	m = next.(*setupModel)
	next, probeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	if m.step != setupStepTesting || probeCmd == nil {
		t.Fatalf("expected compat probe triggered, got step=%v", m.step)
	}

	m = runSetupCmd(m, probeCmd)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	if !m.result.Completed || saved.BaseURL != "http://localhost:11434/v1" || saved.DefaultModel != "compat/llama3.2" {
		t.Fatalf("unexpected compat save result: result=%+v saved=%+v", m.result, saved)
	}
}

func TestSetupWizardProbeFailureRecovery(t *testing.T) {
	var saved ProviderSetup
	m := newSetupModel(SetupConfig{
		Providers: llmprovider.BuiltinProviders(),
		Probe: func(_ context.Context, _ ProviderSetup) ([]runtime.ModelInfo, error) {
			return nil, errors.New("HTTP 401 unauthorized: invalid api key")
		},
		Save: func(setup ProviderSetup) error {
			saved = setup
			return nil
		},
	})

	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	next, _ = m.Update(tea.PasteMsg{Content: "sk-bad"})
	m = next.(*setupModel)
	next, probeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*setupModel)
	m = runSetupCmd(m, probeCmd)

	if m.step != setupStepError {
		t.Fatalf("expected error step on failed probe, got %v", m.step)
	}
	errView := ansi.Strip(m.View().Content)
	if !strings.Contains(errView, "Authentication failed") {
		t.Fatalf("expected friendly auth error message, got:\n%s", errView)
	}

	// Option 2 saves anyway with provider's default model.
	next, _ = m.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	m = next.(*setupModel)
	if !m.result.Completed || !m.result.SavedAnyway || saved.DefaultModel != "deepseek/deepseek-flash" {
		t.Fatalf("expected save-anyway completion, got result=%+v saved=%+v", m.result, saved)
	}
}
