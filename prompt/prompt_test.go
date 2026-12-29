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
	if secPure.Instructions != "You are a support bot." || secPure.Environment != "" || secPure.Tools != "" {
		t.Fatalf("pure business agent should only emit Instructions: %+v", secPure)
	}

	secEnvOnly := prompt.DefaultSections(runtime.PromptState{
		Cwd:               "/repo",
		ExtraWritableDirs: []string{"/extra-rw"},
		Instructions:      "You are a custom agent.",
	})
	if secEnvOnly.Tools != "" || !strings.Contains(secEnvOnly.Environment, "Host:") ||
		!strings.Contains(secEnvOnly.Environment, "Working directory: /repo") ||
		!strings.Contains(secEnvOnly.Environment, "Additional writable directories: /extra-rw") {
		t.Fatalf("expected minimal Environment without Tools when no tools set: %+v", secEnvOnly)
	}
	if strings.Contains(secEnvOnly.Environment, "Permission mode:") {
		t.Fatalf("Environment must not emit Permission mode: %q", secEnvOnly.Environment)
	}

	secToolsWithBash := prompt.DefaultSections(runtime.PromptState{
		Instructions:       "You are a Go reviewer.",
		Tools:              []runtime.ToolSpec{{Name: "read"}, {Name: "bash"}},
		MaxToolConcurrency: 8,
	})
	if secToolsWithBash.Environment != "" ||
		!strings.Contains(secToolsWithBash.Tools, "<tools>") ||
		!strings.Contains(secToolsWithBash.Tools, "up to 8 consecutive read-only tool calls (including pure read-only bash commands)") {
		t.Fatalf("expected <tools> concurrency section with bash note: %+v", secToolsWithBash)
	}

	secToolsNoBash := prompt.DefaultSections(runtime.PromptState{
		Tools:              []runtime.ToolSpec{{Name: "search"}},
		MaxToolConcurrency: 4,
	})
	if strings.Contains(secToolsNoBash.Tools, "bash") || !strings.Contains(secToolsNoBash.Tools, "up to 4 consecutive read-only tool calls") {
		t.Fatalf("expected <tools> without bash mention when bash absent: %+v", secToolsNoBash)
	}

	secToolsWithSubAgent := prompt.DefaultSections(runtime.PromptState{
		Tools: []runtime.ToolSpec{
			{Name: "read", ReadOnly: true},
			{Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}},
			{Name: "subagent", ReadOnly: true, Annotations: runtime.ToolAnnotations{SubAgent: true, Concurrency: runtime.ToolConcurrencyParallel}},
		},
		MaxToolConcurrency: 8,
	})
	if !strings.Contains(secToolsWithSubAgent.Tools, "independent sub-agents") || !strings.Contains(secToolsWithSubAgent.Tools, "interactive") {
		t.Fatalf("expected <tools> to mention parallel sub-agents and interactive barriers: %+v", secToolsWithSubAgent)
	}

	secBoth := prompt.DefaultSections(runtime.PromptState{
		Cwd:                "/repo",
		Instructions:       "You are a Go reviewer.",
		Tools:              []runtime.ToolSpec{{Name: "read"}, {Name: "bash"}},
		MaxToolConcurrency: 8,
	})
	secBoth.Tools = ""
	joined := secBoth.Join()
	if strings.Contains(joined, "<tools>") || !strings.Contains(joined, "You are a Go reviewer.") || !strings.Contains(joined, "/repo") {
		t.Fatalf("expected clean section override via Join(): %q", joined)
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

func TestSubAgentComposerKeepsHostAndOmitsRandomTempDir(t *testing.T) {
	comp := prompt.SubAgentComposer()
	sp1, err := comp.Compose(t.Context(), runtime.PromptState{
		Cwd:          "/tmp/axle-sub-111111",
		Instructions: prompt.DefaultSubAgentInstructions,
	})
	if err != nil {
		t.Fatal(err)
	}
	sp2, err := comp.Compose(t.Context(), runtime.PromptState{
		Cwd:          "/tmp/axle-sub-222222",
		Instructions: prompt.DefaultSubAgentInstructions,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sp1.StaticPrefix != sp2.StaticPrefix {
		t.Fatalf("expected identical StaticPrefix across distinct temp dirs:\n1: %s\n2: %s", sp1.StaticPrefix, sp2.StaticPrefix)
	}
	if !strings.Contains(sp1.StaticPrefix, "<environment>\nHost: ") {
		t.Fatalf("expected static Host in <environment>, got:\n%s", sp1.StaticPrefix)
	}
	if strings.Contains(sp1.StaticPrefix, "axle-sub-") {
		t.Fatalf("StaticPrefix must not leak random temp dir path:\n%s", sp1.StaticPrefix)
	}

	// Without workspace, <environment> is omitted.
	spNoWS, err := comp.Compose(t.Context(), runtime.PromptState{
		Instructions: prompt.DefaultSubAgentInstructions,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(spNoWS.StaticPrefix, "<environment>") {
		t.Fatalf("did not expect <environment> when workspace disabled:\n%s", spNoWS.StaticPrefix)
	}
}
