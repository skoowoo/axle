package skill_test

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/skill"
	"github.com/skoowoo/axle/tool/dispatch"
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
compatibility: Requires kubectl >= 1.28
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

	src := skill.NewDirSource(dir)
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
	if sk.Compatibility != "Requires kubectl >= 1.28" {
		t.Fatalf("compatibility = %q", sk.Compatibility)
	}
	if len(sk.AllowedTools) != 2 || sk.AllowedTools[0] != "read" || sk.AllowedTools[1] != "bash" {
		t.Fatalf("allowedTools = %v", sk.AllowedTools)
	}
	if sk.Metadata["owner"] != "platform" || sk.Metadata["tier"] != "1" {
		t.Fatalf("metadata = %v", sk.Metadata)
	}
	resources, err := src.ListSkillResources(context.Background(), "deploy-app")
	if err != nil || len(resources) != 1 || resources[0] != "references/checklist.md" {
		t.Fatalf("ListSkillResources = %v, err=%v", resources, err)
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

	src := skill.NewDirSource(scanRoot)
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

	fsSrc := skill.NewFSSource(mem, "skills")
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
	staticSrc := skill.NewStaticSource(skill.StaticSkill{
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
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLLMProvider(prov),
		runtime.WithPromptComposer(prompt.NewComposer(prompt.Config{
			Skills: []skill.Source{staticSrc},
		})),
		runtime.WithToolSources(skill.NewToolSource(staticSrc)),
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
	if !strings.Contains(prov.reqs[0].System.StaticPrefix, "<available_skills>") ||
		!strings.Contains(prov.reqs[0].System.StaticPrefix, "load_skill") {
		t.Fatalf("expected prompt to use <available_skills> and load_skill, got: %s", prov.reqs[0].System.StaticPrefix)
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

func TestSkillValidationAndSpecCompliance(t *testing.T) {
	valid := skill.Meta{
		Name:          "deploy-app",
		Description:   "Deploy services safely.",
		Compatibility: "Requires kubectl",
		Path:          "/tmp/skills/deploy-app/SKILL.md",
	}
	if issues := skill.Validate(valid); len(issues) != 0 {
		t.Fatalf("expected valid skill, got issues: %+v", issues)
	}

	invalid := skill.Meta{
		Name:          "Deploy--App",
		Description:   "",
		Compatibility: strings.Repeat("x", skill.MaxCompatibilityLength+1),
		Path:          "/tmp/skills/other-dir/SKILL.md",
	}
	issues := skill.Validate(invalid)
	if len(issues) < 3 {
		t.Fatalf("expected multiple validation issues, got %+v", issues)
	}
}

func TestDirSourceSkipsMissingDescriptionAndStopsAtSkillRoot(t *testing.T) {
	dir := t.TempDir()
	// Skill without description should be ignored per Agent Skills spec.
	noDesc := filepath.Join(dir, "no-desc")
	if err := os.MkdirAll(noDesc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noDesc, "SKILL.md"), []byte("---\nname: no-desc\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Valid skill containing a nested SKILL.md inside references/ (must not be discovered as a separate skill).
	good := filepath.Join(dir, "good-skill")
	if err := os.MkdirAll(filepath.Join(good, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(good, "SKILL.md"), []byte("---\nname: good-skill\ndescription: valid skill\n---\n# Guide\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(good, "references", "SKILL.md"), []byte("---\nname: nested-example\ndescription: example\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := skill.NewDirSource(dir)
	list, err := src.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Name != "good-skill" {
		t.Fatalf("expected only good-skill, got %+v", list)
	}
}

func TestStaticSourceDedupeNormalizeAndErrSkillNotFound(t *testing.T) {
	src := skill.NewStaticSource(
		skill.StaticSkill{
			Name:        "alpha",
			Description: "first",
			Content:     "---\nname: alpha\ndescription: first\n---\n# Alpha Body\n",
			Resources:   map[string]string{"./references/a.md": "ref-a"},
		},
		skill.StaticSkill{
			Name:        "alpha",
			Description: "duplicate ignored",
			Content:     "dup",
		},
	)
	list, err := src.List(context.Background())
	if err != nil || len(list) != 1 || list[0].Description != "first" {
		t.Fatalf("unexpected static list: %+v err=%v", list, err)
	}
	got, err := src.ReadSkill(context.Background(), "alpha", `references\a.md`)
	if err != nil || got != "ref-a" {
		t.Fatalf("normalized resource lookup = %q err=%v", got, err)
	}
	resList, err := src.ListSkillResources(context.Background(), "alpha")
	if err != nil || len(resList) != 1 || resList[0] != "references/a.md" {
		t.Fatalf("ListSkillResources = %v err=%v", resList, err)
	}
	if _, err := src.ReadSkill(context.Background(), "missing", ""); !strings.Contains(err.Error(), skill.ErrSkillNotFound.Error()) {
		t.Fatalf("expected ErrSkillNotFound, got %v", err)
	}
}

func TestAgentHidesLoadSkillWhenEmptyAndPreservesResourceErrors(t *testing.T) {
	// 1. Empty DirSource must NOT expose load_skill tool to the model.
	emptySrc := skill.NewDirSource(t.TempDir())
	prov1 := &skillScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventTextDelta, Delta: "ok"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	ag1, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLLMProvider(prov1),
		runtime.WithPromptComposer(prompt.NewComposer(prompt.Config{
			Skills: []skill.Source{emptySrc},
		})),
		runtime.WithToolSources(skill.NewToolSource(emptySrc)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag1.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hello")},
	}); err != nil {
		t.Fatal(err)
	}
	for _, ts := range prov1.reqs[0].Tools {
		if ts.Name == "load_skill" {
			t.Fatalf("load_skill must not be exposed when 0 skills are available")
		}
	}

	// 2. Multi-source load_skill: strip frontmatter, include companion files, and don't mask resource errors.
	srcA := skill.NewStaticSource(skill.StaticSkill{
		Name:         "deploy",
		Description:  "Deploy service",
		AllowedTools: []string{"read", "bash"},
		Content:      "---\nname: deploy\ndescription: Deploy service\n---\nRun ./deploy.sh\n",
		Resources:    map[string]string{"references/checklist.md": "check"},
	})
	srcB := skill.NewStaticSource(skill.StaticSkill{
		Name:        "other",
		Description: "Other skill",
		Content:     "other body",
	})
	prov2 := &skillScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "t1", Name: "load_skill", Input: json.RawMessage(`{"name":"deploy"}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "t2", Name: "load_skill", Input: json.RawMessage(`{"name":"deploy","path":"references/missing.md"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	ag2, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithLLMProvider(prov2),
		runtime.WithPromptComposer(prompt.NewComposer(prompt.Config{
			Skills: []skill.Source{srcA, srcB},
		})),
		runtime.WithToolSources(skill.NewToolSource(srcA, srcB)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag2.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("deploy now")},
	}); err != nil {
		t.Fatal(err)
	}
	var loadedContent, missingErr string
	for _, m := range prov2.reqs[1].Messages {
		for _, b := range m.Blocks {
			if b.ToolResult == nil {
				continue
			}
			switch b.ToolResult.ToolCallID {
			case "t1":
				loadedContent = b.ToolResult.Content
			case "t2":
				missingErr = b.ToolResult.Content
			}
		}
	}
	if strings.Contains(loadedContent, "---") || !strings.Contains(loadedContent, "Run ./deploy.sh") {
		t.Fatalf("expected stripped frontmatter body, got:\n%s", loadedContent)
	}
	if !strings.Contains(loadedContent, "Allowed tools: read, bash") || !strings.Contains(loadedContent, "references/checklist.md") {
		t.Fatalf("expected allowed tools and companion files in loaded skill, got:\n%s", loadedContent)
	}
	if !strings.Contains(missingErr, "references/missing.md") {
		t.Fatalf("expected resource-level error preserved (not masked by source B), got: %q", missingErr)
	}
}

func TestDirSourceValidateCatchesBrokenAndInvalidSkills(t *testing.T) {
	dir := t.TempDir()
	// 1. Valid skill
	okDir := filepath.Join(dir, "valid-skill")
	if err := os.MkdirAll(okDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(okDir, "SKILL.md"), []byte("---\nname: valid-skill\ndescription: Valid skill description\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2. Missing frontmatter (skipped by List, MUST be caught by Validate)
	noFM := filepath.Join(dir, "no-frontmatter")
	if err := os.MkdirAll(noFM, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noFM, "SKILL.md"), []byte("# No Frontmatter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 3. Missing description (skipped by List, MUST be caught by Validate)
	noDesc := filepath.Join(dir, "no-desc")
	if err := os.MkdirAll(noDesc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noDesc, "SKILL.md"), []byte("---\nname: no-desc\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := skill.NewDirSource(dir)
	listed, err := src.List(context.Background())
	if err != nil || len(listed) != 1 || listed[0].Name != "valid-skill" {
		t.Fatalf("List should return only valid-skill, got %+v err=%v", listed, err)
	}

	results := src.Validate(context.Background())
	if len(results) != 3 {
		t.Fatalf("Validate should inspect all 3 SKILL.md files including broken ones, got %+v", results)
	}
	byName := map[string]skill.ValidationResult{}
	for _, r := range results {
		byName[r.Name] = r
	}
	if !byName["valid-skill"].Valid {
		t.Fatalf("expected valid-skill to pass: %+v", byName["valid-skill"])
	}
	if byName["no-frontmatter"].Valid || len(byName["no-frontmatter"].Issues) == 0 {
		t.Fatalf("expected no-frontmatter to fail: %+v", byName["no-frontmatter"])
	}
	if byName["no-desc"].Valid || len(byName["no-desc"].Issues) == 0 {
		t.Fatalf("expected no-desc to fail: %+v", byName["no-desc"])
	}
}

type countingFS struct {
	base  fstest.MapFS
	opens int
}

func (c *countingFS) Open(name string) (fs.File, error) {
	c.opens++
	return c.base.Open(name)
}

func TestFSSourceCachesScansAndLoadSkillNormalizesDotSlashPath(t *testing.T) {
	cfs := &countingFS{
		base: fstest.MapFS{
			"skills/demo/SKILL.md": {Data: []byte("---\nname: demo\ndescription: Demo skill\n---\n\n# Body\nHello!\n")},
			"skills/demo/ref.md":   {Data: []byte("reference content")},
		},
	}
	src := skill.NewFSSource(cfs, "skills")

	if _, err := src.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	opensAfterList := cfs.opens

	// Subsequent LookupSkill should hit cache (zero additional fs opens).
	if meta, ok := src.LookupSkill("demo"); !ok || meta.Description != "Demo skill" {
		t.Fatalf("LookupSkill failed: %+v ok=%v", meta, ok)
	}
	if cfs.opens != opensAfterList {
		t.Fatalf("expected FSSource LookupSkill to use cache without rescanning (opens %d -> %d)", opensAfterList, cfs.opens)
	}

	// load_skill with "./SKILL.md" must still strip frontmatter and wrap in <skill>.
	loader := skill.NewLoadSkillTool(src)
	res, err := loader.Execute(context.Background(), runtime.ToolCall{
		ID:    "s1",
		Name:  "load_skill",
		Input: json.RawMessage(`{"name":"demo","path":"./SKILL.md"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("load_skill failed: %+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, `<skill name="demo">`) || strings.Contains(res.Content, "description: Demo skill") {
		t.Fatalf("expected ./SKILL.md to return formatted skill body without frontmatter:\n%s", res.Content)
	}

	// StaticSource metadata must be defensively cloned.
	static := skill.NewStaticSource(skill.StaticSkill{
		Name:        "st",
		Description: "desc",
		Metadata:    map[string]string{"owner": "core"},
	})
	m1, _ := static.LookupSkill("st")
	m1.Metadata["owner"] = "mutated"
	m2, _ := static.LookupSkill("st")
	if m2.Metadata["owner"] != "core" {
		t.Fatalf("StaticSource leaked mutable metadata map: %+v", m2.Metadata)
	}
}

func TestSkillToolSourceUsesDirSourceCacheAcrossSteps(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\ndescription: demo skill\n---\n# Body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := skill.NewDirSource(dir)
	if list, err := src.List(context.Background()); err != nil || len(list) != 1 {
		t.Fatalf("List: %v %v", list, err)
	}
	// Remove directory on disk: subsequent step calls within the same run should use the cached index.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	ts := skill.NewToolSource(src)
	tools, err := ts.Tools(context.Background(), runtime.ToolSourceState{Step: 1})
	if err != nil || len(tools) != 1 || tools[0].Spec().Name != "load_skill" {
		t.Fatalf("expected cached load_skill tool without rescanning disk, got %v err=%v", tools, err)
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
