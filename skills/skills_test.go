package skills_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/skills"
)

func TestDirSourceFrontmatterMultilineAndFields(t *testing.T) {
	dir := t.TempDir()
	skDir := filepath.Join(dir, "deploy")
	if err := os.MkdirAll(filepath.Join(skDir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := `---
name: deploy-app
description: >
  Deploy services safely to staging
  and production environments.
license: MIT
allowed-tools:
  - read
  - bash
metadata:
  owner: platform
  tier: "1"
---
# Deploy App
Always run health checks.
`
	if err := os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skDir, "references", "checklist.md"), []byte("1. Backup DB\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := skills.NewDirSource(dir)
	list, err := src.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 skill, got %d", len(list))
	}
	sk := list[0]
	if sk.Name != "deploy-app" {
		t.Fatalf("name = %q", sk.Name)
	}
	if sk.Description != "Deploy services safely to staging and production environments." {
		t.Fatalf("multiline description = %q", sk.Description)
	}
	if sk.License != "MIT" {
		t.Fatalf("license = %q", sk.License)
	}
	if len(sk.AllowedTools) != 2 || sk.AllowedTools[0] != "read" || sk.AllowedTools[1] != "bash" {
		t.Fatalf("allowedTools = %v", sk.AllowedTools)
	}
	if sk.Metadata["owner"] != "platform" || sk.Metadata["tier"] != "1" {
		t.Fatalf("metadata = %v", sk.Metadata)
	}

	// ReadSkill default (SKILL.md) and companion resource.
	body, err := src.ReadSkill(context.Background(), "deploy-app", "")
	if err != nil || !strings.Contains(body, "Always run health checks.") {
		t.Fatalf("ReadSkill SKILL.md: %q, err=%v", body, err)
	}
	ref, err := src.ReadSkill(context.Background(), "deploy-app", "references/checklist.md")
	if err != nil || !strings.Contains(ref, "Backup DB") {
		t.Fatalf("ReadSkill reference: %q, err=%v", ref, err)
	}
	if _, err := src.ReadSkill(context.Background(), "deploy-app", "../escape.txt"); err == nil {
		t.Fatal("expected path traversal to be rejected")
	}
}

func TestDirSourceFollowsSymlinksAndHandlesCycles(t *testing.T) {
	realRoot := t.TempDir()
	realSkill := filepath.Join(realRoot, "linked-skill")
	if err := os.MkdirAll(realSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realSkill, "SKILL.md"), []byte("---\nname: linked\ndescription: via symlink\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	scanRoot := t.TempDir()
	if err := os.Symlink(realSkill, filepath.Join(scanRoot, "linked-skill")); err != nil {
		t.Fatal(err)
	}
	// Introduce a symlink cycle back to scanRoot to verify cycle detection.
	if err := os.Symlink(scanRoot, filepath.Join(realSkill, "loop")); err != nil {
		t.Fatal(err)
	}

	src := skills.NewDirSource(scanRoot)
	list, err := src.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Name != "linked" {
		t.Fatalf("expected symlinked skill 'linked', got %+v", list)
	}
}

func TestFSSourceAndStaticSourceWithAgentLoadSkillTool(t *testing.T) {
	mem := fstest.MapFS{
		"skills/triage/SKILL.md": &fstest.MapFile{
			Data: []byte("---\nname: triage\ndescription: |\n  Line one\n  Line two\n---\n# Triage Guide\nStep 1: classify.\n"),
		},
		"skills/triage/references/labels.txt": &fstest.MapFile{
			Data: []byte("bug,feature,docs\n"),
		},
	}

	fsSrc := skills.NewFSSource(mem, "skills")
	list, err := fsSrc.List(context.Background())
	if err != nil || len(list) != 1 || list[0].Name != "triage" {
		t.Fatalf("FSSource List = %+v, err=%v", list, err)
	}
	if !strings.Contains(list[0].Description, "Line one\nLine two") {
		t.Fatalf("literal block scalar = %q", list[0].Description)
	}
	res, err := fsSrc.ReadSkill(context.Background(), "triage", "references/labels.txt")
	if err != nil || strings.TrimSpace(res) != "bug,feature,docs" {
		t.Fatalf("FSSource ReadSkill = %q, err=%v", res, err)
	}
	if _, err := fsSrc.ReadSkill(context.Background(), "triage", "../../etc/passwd"); err == nil {
		t.Fatal("expected FSSource traversal error")
	}

	// Verify agent automatically exposes load_skill without any disk read tool.
	staticSrc := skills.NewStaticSource(skills.StaticSkill{
		Name:        "briefing",
		Description: "Generate daily executive briefing",
		Content:     "Use 3 bullets max.",
	})
	prov := &skillScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "s1", Name: "load_skill", Input: json.RawMessage(`{"name":"briefing"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "ready"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	ag, err := runtime.New(
		runtime.WithProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithSkillSource(staticSrc),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("make a briefing")},
	}); err != nil {
		t.Fatal(err)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(prov.reqs))
	}
	if !strings.Contains(prov.reqs[0].System.StaticPrefix, "load_skill") {
		t.Fatalf("expected prompt to mention load_skill, got: %s", prov.reqs[0].System.StaticPrefix)
	}
	foundBody := false
	for _, m := range prov.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && strings.Contains(b.ToolResult.Content, "Use 3 bullets max.") {
				foundBody = true
			}
		}
	}
	if !foundBody {
		t.Fatalf("expected load_skill to return skill body, got %+v", prov.reqs[1].Messages)
	}
}

type skillScriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *skillScriptProvider) ID() string { return "mock" }
func (p *skillScriptProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *skillScriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	evs := p.turns[p.idx]
	p.idx++
	return &skillSliceStream{evs: evs}, nil
}

type skillSliceStream struct {
	evs []runtime.ModelEvent
	i   int
}

func (s *skillSliceStream) Next() (runtime.ModelEvent, error) {
	if s.i >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}
func (s *skillSliceStream) Close() error { return nil }
