package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skill"
)

func TestRenderSkillsListWrapsOnWordsAndGroupsBySource(t *testing.T) {
	cwd := "/workspace/proj"
	projDir := "/workspace/proj/.agents/skills"
	userDir := "/custom/shared"

	list := []runtime.SkillMeta{
		{
			Name:        "design-taste-frontend",
			Description: "Anti-slop frontend skill for landing pages, portfolios, and redesigns. The agent reads the brief, infers the right design direction, and ships interfaces that do not look templated.",
			Path:        projDir + "/design-taste-frontend/SKILL.md",
		},
		{
			Name:        "paseo",
			Description: "Paseo reference for managing hosts, projects, workspaces, workspace scripts, agents, schedules, and heartbeats.",
			Path:        userDir + "/paseo/SKILL.md",
		},
	}

	var buf bytes.Buffer
	renderSkillsList(&buf, list, skillListRenderOpts{
		cwd:       cwd,
		extraDirs: []string{userDir},
		dirs:      []string{userDir, projDir},
		styled:    false,
		width:     76,
	})
	out := buf.String()

	if !strings.Contains(out, "Project ("+projDir+") · 1 skill") {
		t.Fatalf("expected Project group header, got:\n%s", out)
	}
	if !strings.Contains(out, "Custom ("+userDir+") · 1 skill") {
		t.Fatalf("expected Custom group header, got:\n%s", out)
	}
	// Ensure no awkward mid-word splits and clean ellipsis truncation on 2-line default output.
	if !strings.Contains(out, "the right design direction") || !strings.Contains(out, "heartbeats.") {
		t.Fatalf("unexpected word break in output:\n%s", out)
	}
	if !strings.Contains(out, "…") {
		t.Fatalf("expected long description truncated cleanly with ellipsis:\n%s", out)
	}
	// Higher-priority group (first in dirs: Project when listed first) appears at the bottom for terminal ergonomics.
	idxProject := strings.Index(out, "Project ("+projDir+")")
	idxCustom := strings.Index(out, "Custom ("+userDir+")")
	if !(idxCustom >= 0 && idxProject >= 0 && idxCustom < idxProject) {
		t.Fatalf("expected groups ordered with highest-priority group at bottom, got:\n%s", out)
	}
}

func TestHeadlessLoadSkillSummaryAndReadOnly(t *testing.T) {
	tl := skill.NewLoadSkillTool(skill.NewStaticSource(skill.StaticSkill{Name: "paseo", Description: "demo", Content: "body"}))
	if tl == nil || !tl.Spec().ReadOnly {
		t.Fatal("expected load_skill tool spec to declare ReadOnly=true")
	}
	if got := tui.FormatToolSummary("load_skill", []byte(`{"name":"paseo"}`), "/repo"); got != "paseo" {
		t.Fatalf("summary = %q, want paseo", got)
	}
	if got := tui.FormatToolSummary("load_skill", []byte(`{"name":"paseo","path":"references/cli.md"}`), "/repo"); got != "paseo · references/cli.md" {
		t.Fatalf("summary with path = %q", got)
	}
}
