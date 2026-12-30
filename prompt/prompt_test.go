package prompt_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
)

func TestDefaultSectionsAreIndependentAndCustomizable(t *testing.T) {
	secPure := prompt.DefaultSections(prompt.SectionInput{
		Instructions: "You are a support bot.",
	})
	if secPure.Instructions != "You are a support bot." || secPure.Environment != "" || secPure.Tools != "" {
		t.Fatalf("pure business agent should only emit Instructions: %+v", secPure)
	}

	secEnvOnly := prompt.DefaultSections(prompt.SectionInput{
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

	secToolsWithBash := prompt.DefaultSections(prompt.SectionInput{
		Instructions:       "You are a Go reviewer.",
		Tools:              []runtime.ToolSpec{{Name: "read"}, {Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}},
		MaxToolConcurrency: 8,
	})
	if secToolsWithBash.Environment != "" ||
		!strings.Contains(secToolsWithBash.Tools, "<tools>") ||
		!strings.Contains(secToolsWithBash.Tools, "up to 8 consecutive read-only tool calls (including pure read-only bash commands)") {
		t.Fatalf("expected <tools> concurrency section with bash note: %+v", secToolsWithBash)
	}

	secToolsNoBash := prompt.DefaultSections(prompt.SectionInput{
		Tools:              []runtime.ToolSpec{{Name: "search"}},
		MaxToolConcurrency: 4,
	})
	if strings.Contains(secToolsNoBash.Tools, "bash") || !strings.Contains(secToolsNoBash.Tools, "up to 4 consecutive read-only tool calls") {
		t.Fatalf("expected <tools> without bash mention when bash absent: %+v", secToolsNoBash)
	}

	secToolsWithSubAgent := prompt.DefaultSections(prompt.SectionInput{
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

	secBoth := prompt.DefaultSections(prompt.SectionInput{
		Cwd:                "/repo",
		Instructions:       "You are a Go reviewer.",
		Tools:              []runtime.ToolSpec{{Name: "read"}, {Name: "bash", Annotations: runtime.ToolAnnotations{Shell: true}}},
		MaxToolConcurrency: 8,
	})
	secBoth.Tools = ""
	joined := secBoth.Join()
	if strings.Contains(joined, "<tools>") || !strings.Contains(joined, "You are a Go reviewer.") || !strings.Contains(joined, "/repo") {
		t.Fatalf("expected clean section override via Join(): %q", joined)
	}

	// Long skill descriptions are truncated cleanly to keep StaticPrefix compact.
	longDesc := strings.Repeat("详细描述说明", 80)
	secSkill := prompt.DefaultSections(prompt.SectionInput{
		Skills: []skill.Meta{{Name: "verbose-skill", Description: longDesc}},
	})
	if !strings.Contains(secSkill.Skills, "…") || len([]rune(secSkill.Skills)) >= len([]rune(longDesc)) {
		t.Fatalf("expected long skill description truncated cleanly: %q", secSkill.Skills)
	}
}

func TestSubAgentComposerKeepsHostAndOmitsRandomTempDir(t *testing.T) {
	comp1 := prompt.NewComposer(prompt.Config{
		Cwd:          "/tmp/axle-sub-111111",
		Instructions: prompt.DefaultSubAgentInstructions,
		SubAgent:     true,
	})
	sp1, err := comp1.Compose(t.Context(), runtime.PromptState{})
	if err != nil {
		t.Fatal(err)
	}
	comp2 := prompt.NewComposer(prompt.Config{
		Cwd:          "/tmp/axle-sub-222222",
		Instructions: prompt.DefaultSubAgentInstructions,
		SubAgent:     true,
	})
	sp2, err := comp2.Compose(t.Context(), runtime.PromptState{})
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
	compNoWS := prompt.NewComposer(prompt.Config{
		Instructions: prompt.DefaultSubAgentInstructions,
		SubAgent:     true,
	})
	spNoWS, err := compNoWS.Compose(t.Context(), runtime.PromptState{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(spNoWS.StaticPrefix, "<environment>") {
		t.Fatalf("did not expect <environment> when workspace disabled:\n%s", spNoWS.StaticPrefix)
	}
}

type promptSliceStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *promptSliceStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}
func (s *promptSliceStream) Close() error { return nil }

type promptCaptureProvider struct {
	reqs []runtime.ModelRequest
}

func (p *promptCaptureProvider) ID() string { return "prompt-capture" }
func (p *promptCaptureProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	return &promptSliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "ok"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestProjectContextLoadsAGENTS(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("always use tabs"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Core runtime.New performs no implicit disk reads unless a ProjectContextSource is supplied.
	provNoDisk := &promptCaptureProvider{}
	agPure, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(provNoDisk),
		runtime.WithSessionMeta(runtime.SessionMeta{Cwd: dir}),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if _, err := agPure.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(provNoDisk.reqs) != 1 || strings.Contains(provNoDisk.reqs[0].System.StaticPrefix, "always use tabs") {
		t.Fatalf("expected runtime.New without ProjectContextSource not to read AGENTS.md, got %+v", provNoDisk.reqs)
	}

	// Explicit DefaultProjectContextSource loads AGENTS.md.
	prov := &promptCaptureProvider{}
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(prov),
		runtime.WithSessionMeta(runtime.SessionMeta{Cwd: dir}),
		runtime.WithPromptComposer(prompt.NewComposer(prompt.Config{
			Cwd:            dir,
			ProjectContext: prompt.DefaultProjectContextSource(),
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(prov.reqs) != 1 || !strings.Contains(prov.reqs[0].System.StaticPrefix, "always use tabs") {
		t.Fatalf("expected AGENTS.md in system prompt, got %+v", prov.reqs)
	}
}
