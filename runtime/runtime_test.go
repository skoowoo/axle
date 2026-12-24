package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/sandbox"
)

type scriptedStream struct {
	events []agent.ModelEvent
	idx    int
}

func (s *scriptedStream) Next() (agent.ModelEvent, error) {
	if s.idx >= len(s.events) {
		return agent.ModelEvent{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *scriptedStream) Close() error { return nil }

type scriptedProvider struct {
	last agent.ModelRequest
	next func(call int, req agent.ModelRequest) []agent.ModelEvent
	n    int
}

func (p *scriptedProvider) ID() string { return "mock" }

func (p *scriptedProvider) Stream(_ context.Context, req agent.ModelRequest) (agent.ModelStream, error) {
	p.last = req
	call := p.n
	p.n++
	return &scriptedStream{events: p.next(call, req)}, nil
}

func (p *scriptedProvider) ListModels(context.Context) ([]agent.ModelInfo, error) {
	return nil, nil
}

type staticSkills []agent.SkillMeta

func (s staticSkills) List(context.Context) ([]agent.SkillMeta, error) { return s, nil }

func TestOpenUsesHostSkillSource(t *testing.T) {
	cwd := t.TempDir()
	skillDir := t.TempDir()
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("---\nname: host-skill\ndescription: from host\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(int, agent.ModelRequest) []agent.ModelEvent {
		return []agent.ModelEvent{
			{Type: agent.ModelEventTextDelta, Delta: "ok"},
			{Type: agent.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Provider:    prov,
		Model:       "mock/test",
		Cwd:         cwd,
		SkillSource: staticSkills{{Name: "host-skill", Description: "from host", Path: skillPath}},
		Permission:  permission.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), agent.RunInput{
		Blocks:    []agent.ContentBlock{agent.TextBlock("hi")},
		NoPersist: true,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prov.last.System.StaticPrefix, skillPath) {
		t.Fatalf("prompt missing host skill path %q:\n%s", skillPath, prov.last.System.StaticPrefix)
	}
}

func TestOpenDoesNotScanHomeSkillsByDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skillDir := filepath.Join(home, ".claude", "skills", "home-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("---\nname: home-skill\ndescription: hidden\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(int, agent.ModelRequest) []agent.ModelEvent {
		return []agent.ModelEvent{
			{Type: agent.ModelEventTextDelta, Delta: "ok"},
			{Type: agent.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Provider:   prov,
		Model:      "mock/test",
		Cwd:        t.TempDir(),
		Permission: permission.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), agent.RunInput{
		Blocks:    []agent.ContentBlock{agent.TextBlock("hi")},
		NoPersist: true,
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prov.last.System.StaticPrefix, "home-skill") {
		t.Fatalf("default Open scanned home skills:\n%s", prov.last.System.StaticPrefix)
	}
}

func TestOpenAllowsSkillSourcePathsOutsideCwd(t *testing.T) {
	cwd := t.TempDir()
	skillDir := t.TempDir()
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("skill-body"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(call int, _ agent.ModelRequest) []agent.ModelEvent {
		if call == 0 {
			input, _ := json.Marshal(map[string]string{"path": skillPath})
			return []agent.ModelEvent{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "r1", Name: "read", Input: input}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []agent.ModelEvent{
			{Type: agent.ModelEventTextDelta, Delta: "read"},
			{Type: agent.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Provider:    prov,
		Model:       "mock/test",
		Cwd:         cwd,
		SkillSource: staticSkills{{Name: "outside", Description: "outside cwd", Path: skillPath}},
		Permission:  permission.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), agent.RunInput{
		Blocks:    []agent.ContentBlock{agent.TextBlock("read skill")},
		NoPersist: true,
	}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, msg := range lastToolResults(prov.last) {
		if strings.Contains(msg, "skill-body") {
			found = true
		}
		if strings.Contains(msg, "outside allowed workspace") {
			t.Fatalf("skill path was blocked: %s", msg)
		}
	}
	if !found {
		t.Fatalf("expected skill body in tool results, last request = %+v", prov.last.Messages)
	}
}

func TestOpenWrapFSCanDenyPaths(t *testing.T) {
	cwd := t.TempDir()
	secret := filepath.Join(cwd, "secret.txt")
	if err := os.WriteFile(secret, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{next: func(call int, _ agent.ModelRequest) []agent.ModelEvent {
		if call == 0 {
			return []agent.ModelEvent{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID: "r1", Name: "read", Input: json.RawMessage(`{"path":"secret.txt"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			}
		}
		return []agent.ModelEvent{
			{Type: agent.ModelEventTextDelta, Delta: "done"},
			{Type: agent.ModelEventDone, StopReason: "end_turn"},
		}
	}}
	rt, err := Open(context.Background(), Config{
		Provider:   prov,
		Model:      "mock/test",
		Cwd:        cwd,
		Permission: permission.ModeBypass,
		WrapFS: func(fs sandbox.FS) sandbox.FS {
			return denyFS{inner: fs, deny: secret}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Agent.Run(context.Background(), agent.RunInput{
		Blocks:    []agent.ContentBlock{agent.TextBlock("read secret")},
		NoPersist: true,
	}); err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, msg := range lastToolResults(prov.last) {
		if strings.Contains(msg, "denied") {
			blocked = true
		}
		if strings.Contains(msg, "nope") {
			t.Fatal("WrapFS allowed denied file contents")
		}
	}
	if !blocked {
		t.Fatalf("expected WrapFS deny error, got %v", lastToolResults(prov.last))
	}
}

func lastToolResults(req agent.ModelRequest) []string {
	var out []string
	for _, msg := range req.Messages {
		for _, b := range msg.Blocks {
			if b.Type == agent.BlockToolResult && b.ToolResult != nil {
				out = append(out, b.ToolResult.Content)
			}
		}
	}
	return out
}

type denyFS struct {
	inner sandbox.FS
	deny  string
}

func (d denyFS) Resolve(path string) (string, error) {
	abs, err := d.inner.Resolve(path)
	if err != nil {
		return "", err
	}
	deny := d.deny
	if resolved, err := filepath.EvalSymlinks(deny); err == nil {
		deny = resolved
	}
	if abs == deny {
		return "", errDenied
	}
	return abs, nil
}

func (d denyFS) ReadFile(path string) ([]byte, error) {
	if _, err := d.Resolve(path); err != nil {
		return nil, err
	}
	return d.inner.ReadFile(path)
}

func (d denyFS) WriteFile(path string, data []byte, perm os.FileMode) error {
	if _, err := d.Resolve(path); err != nil {
		return err
	}
	return d.inner.WriteFile(path, data, perm)
}

func (d denyFS) Walk(root string, fn func(path string, isDir bool) error) error {
	return d.inner.Walk(root, fn)
}

var errDenied = errString("denied")

type errString string

func (e errString) Error() string { return string(e) }
