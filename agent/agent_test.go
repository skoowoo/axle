package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/sandbox"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
)

type scriptProvider struct {
	turns [][]agent.ModelEvent
	reqs  []agent.ModelRequest
	idx   int
}

func (p *scriptProvider) ID() string { return "script" }

func (p *scriptProvider) ListModels(_ context.Context) ([]agent.ModelInfo, error) {
	return []agent.ModelInfo{{ID: "script/mock", Provider: "script", Label: "Mock"}}, nil
}

func (p *scriptProvider) Stream(_ context.Context, req agent.ModelRequest) (agent.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	var evs []agent.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &sliceStream{evs: evs}, nil
}

type sliceStream struct {
	evs []agent.ModelEvent
	pos int
}

func (s *sliceStream) Next() (agent.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return agent.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}

func (s *sliceStream) Close() error { return nil }

func TestAgentToolLoopAndMemFS(t *testing.T) {
	memFS := sandbox.NewMemFS(map[string]string{
		"/notes/todo.md": "hello world\n",
	})
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "tc-1",
					Name:  "edit",
					Input: json.RawMessage(`{"path":"/notes/todo.md","old_text":"world","new_text":"axle"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: agent.ModelEventTextDelta, Delta: "Updated todo.md."},
				{Type: agent.ModelEventUsage, Usage: &agent.Usage{InputTokens: 100, OutputTokens: 20}},
				{Type: agent.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var locations []agent.Location
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithModel("script/mock"),
		agent.WithTools(tool.DefaultBuiltins(memFS, nil)...),
		agent.WithPermissionPolicy(permission.New(permission.ModeBypass)),
		agent.WithEventSink(agent.EventSinkFunc(func(ev agent.Event) {
			if ev.Type == agent.EventToolEnd && ev.ToolResult != nil {
				locations = append(locations, ev.ToolResult.Locations...)
			}
		})),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	res, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("replace world with axle")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Steps != 2 {
		t.Fatalf("expected 2 steps, got %d", res.Steps)
	}
	if got := memFS.Snapshot()["/notes/todo.md"]; got != "hello axle\n" {
		t.Fatalf("unexpected file content: %q", got)
	}
	if len(locations) != 1 || locations[0].Path != "/notes/todo.md" || locations[0].Action != "write" {
		t.Fatalf("unexpected locations: %+v", locations)
	}
}

func TestCustomCompactorAndJSONLSession(t *testing.T) {
	store, err := session.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewJSONLStore: %v", err)
	}
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{{Type: agent.ModelEventTextDelta, Delta: "first reply"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
			{{Type: agent.ModelEventTextDelta, Delta: "second reply"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	compacted := false
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithSessionStore(store),
		agent.WithCompactTrigger(agent.CompactTriggerFunc(func(_ context.Context, s agent.CompactState) (bool, string) {
			return s.StepsSinceLastCompact >= 1, "step_limit"
		})),
		agent.WithCompactor(agent.CompactorFunc(func(_ context.Context, _ agent.CompactState) (agent.CompactOutput, error) {
			compacted = true
			return agent.CompactOutput{Summary: "custom compacted state"}, nil
		})),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	r1, err := ag.Run(context.Background(), agent.RunInput{
		SessionID: "session-1",
		Blocks:    []agent.ContentBlock{agent.TextBlock("turn 1")},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if compacted {
		t.Fatalf("should not compact on turn 1")
	}

	_, err = ag.Run(context.Background(), agent.RunInput{
		SessionID: r1.SessionID,
		Blocks:    []agent.ContentBlock{agent.TextBlock("turn 2")},
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !compacted {
		t.Fatalf("expected custom compactor to run on turn 2")
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("expected 2 model requests, got %d", len(prov.reqs))
	}
	var sawSummary, sawTurn2 bool
	for _, m := range prov.reqs[1].Messages {
		text := m.Text()
		if strings.Contains(text, "custom compacted state") {
			sawSummary = true
		}
		if strings.Contains(text, "turn 2") {
			sawTurn2 = true
		}
	}
	if !sawSummary || !sawTurn2 {
		t.Fatalf("expected compacted summary and current user turn, got: %+v", prov.reqs[1].Messages)
	}
}

func TestPermissionPolicyReadOnlyDeniesWrite(t *testing.T) {
	memFS := sandbox.NewMemFS(nil)
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "tc-w",
					Name:  "write",
					Input: json.RawMessage(`{"path":"/a.md","content":"nope"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "denied"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithTools(tool.DefaultBuiltins(memFS, nil)...),
		agent.WithPermissionPolicy(permission.New(permission.ModeReadOnly)),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("write file")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(memFS.Snapshot()) != 0 {
		t.Fatalf("expected no files written in read-only mode")
	}
}

func TestGlobGrepConcurrentReadOnlyBatch(t *testing.T) {
	memFS := sandbox.NewMemFS(map[string]string{
		"/provider/presets.go": "func NewDeepSeek() {}\n",
		"/provider/router.go":  "type Router struct{}\n",
	})
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "tc-g1",
					Name:  "glob",
					Input: json.RawMessage(`{"pattern":"*.go"}`),
				}},
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "tc-g2",
					Name:  "grep",
					Input: json.RawMessage(`{"pattern":"NewDeepSeek"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: agent.ModelEventTextDelta, Delta: "found"},
				{Type: agent.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var toolResults []agent.ToolResult
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithTools(tool.DefaultBuiltins(memFS, nil)...),
		agent.WithPermissionPolicy(permission.New(permission.ModeSafe)),
		agent.WithEventSink(agent.EventSinkFunc(func(ev agent.Event) {
			if ev.Type == agent.EventToolEnd && ev.ToolResult != nil {
				toolResults = append(toolResults, *ev.ToolResult)
			}
		})),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	res, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("find presets")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Steps != 2 || len(toolResults) != 2 {
		t.Fatalf("expected 2 steps and 2 tool results, got steps=%d results=%d", res.Steps, len(toolResults))
	}
	for _, tr := range toolResults {
		if tr.IsError {
			t.Fatalf("unexpected tool error on %s: %s", tr.Name, tr.Content)
		}
	}
}

func TestMidRunCompactorKeepsLiveTail(t *testing.T) {
	memFS := sandbox.NewMemFS(map[string]string{"/a.md": "hello\n"})
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{{Type: agent.ModelEventTextDelta, Delta: "seeded"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "tc-r",
					Name:  "read",
					Input: json.RawMessage(`{"path":"/a.md"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "done"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithTools(tool.DefaultBuiltins(memFS, nil)...),
		agent.WithPermissionPolicy(permission.New(permission.ModeBypass)),
		agent.WithCompactTrigger(agent.CompactTriggerFunc(func(_ context.Context, s agent.CompactState) (bool, string) {
			return s.StepsSinceLastCompact >= 2, "step_limit"
		})),
		agent.WithCompactor(agent.CompactorFunc(func(_ context.Context, _ agent.CompactState) (agent.CompactOutput, error) {
			return agent.CompactOutput{Summary: "live-tail summary"}, nil
		})),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	r1, err := ag.Run(context.Background(), agent.RunInput{
		SessionID: "mid-run",
		Blocks:    []agent.ContentBlock{agent.TextBlock("seed history")},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if _, err := ag.Run(context.Background(), agent.RunInput{
		SessionID: r1.SessionID,
		Blocks:    []agent.ContentBlock{agent.TextBlock("keep this turn")},
	}); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if len(prov.reqs) != 3 {
		t.Fatalf("expected 3 model requests, got %d", len(prov.reqs))
	}
	var sawSummary, sawUser, sawTool, sawSeed bool
	for _, m := range prov.reqs[2].Messages {
		text := m.Text()
		if strings.Contains(text, "live-tail summary") {
			sawSummary = true
		}
		if strings.Contains(text, "keep this turn") {
			sawUser = true
		}
		if strings.Contains(text, "seed history") {
			sawSeed = true
		}
		for _, b := range m.Blocks {
			if b.ToolResult != nil && strings.Contains(b.ToolResult.Content, "hello") {
				sawTool = true
			}
		}
	}
	if !sawSummary || !sawUser || !sawTool || sawSeed {
		t.Fatalf("expected compacted prefix and live tail, got: %+v", prov.reqs[2].Messages)
	}
}

func TestDefaultPermissionPolicyDeniesMutatingTools(t *testing.T) {
	memFS := sandbox.NewMemFS(nil)
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "tc-w",
					Name:  "write",
					Input: json.RawMessage(`{"path":"/a.md","content":"nope"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "denied"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithTools(tool.DefaultBuiltins(memFS, nil)...),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("write file")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(memFS.Snapshot()) != 0 {
		t.Fatalf("expected default permission to block writes")
	}
}

func TestApproverErrorFailsRun(t *testing.T) {
	memFS := sandbox.NewMemFS(nil)
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{
					ID:    "tc-w",
					Name:  "write",
					Input: json.RawMessage(`{"path":"/a.md","content":"nope"}`),
				}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: agent.ModelEventTextDelta, Delta: "should not run"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithTools(tool.DefaultBuiltins(memFS, nil)...),
		agent.WithPermissionPolicy(permission.New(permission.ModeSafe)),
		agent.WithApprover(agent.ApproverFunc(func(context.Context, agent.ToolCall, string) (bool, error) {
			return false, errors.New("approval required for write; re-run with --permission-mode bypass")
		})),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	res, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("write file")},
	})
	if err == nil {
		t.Fatal("expected approval error to fail the run")
	}
	if res == nil || res.StopReason != "error" {
		t.Fatalf("expected error stop reason, got %+v", res)
	}
	if len(memFS.Snapshot()) != 0 {
		t.Fatalf("expected write to be blocked")
	}
	if prov.idx != 1 {
		t.Fatalf("expected run to stop after the denied tool call, turns used=%d", prov.idx)
	}
}

func TestProjectContextLoadsAGENTS(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("always use tabs"), 0o644); err != nil {
		t.Fatal(err)
	}
	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{{Type: agent.ModelEventTextDelta, Delta: "ok"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithCwd(dir),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("hi")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(prov.reqs) != 1 || !strings.Contains(prov.reqs[0].System.StaticPrefix, "always use tabs") {
		t.Fatalf("expected AGENTS.md in system prompt, got %+v", prov.reqs)
	}
}
