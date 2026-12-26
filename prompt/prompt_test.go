package prompt_test

import (
	"strings"
	"testing"

	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
)

func TestDefaultSectionsAreIndependentAndCustomizable(t *testing.T) {
	secPure := prompt.DefaultSections(runtime.PromptState{
		Instructions: "You are a support bot.",
	})
	if secPure.Instructions != "You are a support bot." || secPure.Discipline != "" || secPure.Environment != "" {
		t.Fatalf("pure business agent should only emit Instructions: %+v", secPure)
	}

	secEnvOnly := prompt.DefaultSections(runtime.PromptState{
		Cwd:          "/repo",
		Instructions: "You are a custom agent.",
	})
	if secEnvOnly.Discipline != "" || !strings.Contains(secEnvOnly.Environment, "/repo") {
		t.Fatalf("expected Environment without Discipline when Cwd set and no workspace tools: %+v", secEnvOnly)
	}

	secDiscOnly := prompt.DefaultSections(runtime.PromptState{
		Instructions: "You are a Go reviewer.",
		Tools:        []runtime.ToolSpec{{Name: "read"}, {Name: "bash"}},
	})
	if secDiscOnly.Environment != "" || !strings.Contains(secDiscOnly.Discipline, "Read files with read") || !strings.Contains(secDiscOnly.Discipline, "Use bash") {
		t.Fatalf("expected Discipline without Environment when workspace tools set and no Cwd: %+v", secDiscOnly)
	}

	secBoth := prompt.DefaultSections(runtime.PromptState{
		Cwd:          "/repo",
		Instructions: "You are a Go reviewer.",
		Tools:        []runtime.ToolSpec{{Name: "read"}, {Name: "bash"}},
	})
	secBoth.Discipline = ""
	joined := secBoth.Join()
	if strings.Contains(joined, "<workspace_discipline>") || !strings.Contains(joined, "You are a Go reviewer.") || !strings.Contains(joined, "/repo") {
		t.Fatalf("expected clean section override via Join(): %q", joined)
	}

	secPermOnly := prompt.DefaultSections(runtime.PromptState{
		Instructions:       "Pure tool agent.",
		PermissionModeHint: "readonly",
	})
	if !strings.Contains(secPermOnly.Environment, "Permission mode: readonly") {
		t.Fatalf("expected PermissionModeHint emitted even when Cwd is empty: %+v", secPermOnly)
	}

	// Long skill descriptions are truncated cleanly to keep StaticPrefix compact.
	longDesc := strings.Repeat("详细描述说明", 80)
	secSkill := prompt.DefaultSections(runtime.PromptState{
		Skills: []runtime.SkillMeta{{Name: "verbose-skill", Description: longDesc}},
	})
	if !strings.Contains(secSkill.Skills, "…") || len([]rune(secSkill.Skills)) >= len([]rune(longDesc)) {
		t.Fatalf("expected long skill description truncated cleanly: %q", secSkill.Skills)
	}
}
