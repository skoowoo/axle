package session_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/builtin"
	"github.com/skoowoo/axle/workspace"
)

type scriptCompactProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *scriptCompactProvider) ID() string { return "compact-script" }
func (p *scriptCompactProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &sliceStream{evs: evs}, nil
}

func TestCustomCompactorAndJSONLSession(t *testing.T) {
	st, err := store.NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewJSONLStore: %v", err)
	}
	prov := &scriptCompactProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "first reply"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "second reply"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	compacted := false
	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session: axle.SessionConfig{Store: st, Engine: session.NewCompactionEngine(
			session.WithTrigger(session.TriggerFunc(func(_ context.Context, s session.CompactState) (bool, string) {
				return s.StepsSinceLastCompact >= 1, "step_limit"
			})),
			session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
				compacted = true
				return session.CompactOutput{Summary: "custom compacted state"}, nil
			})),
		)},
	})
	if err != nil {
		t.Fatalf("axle.Open: %v", err)
	}

	r1, err := ag.Run(context.Background(), axle.RunInput{
		SessionID: "session-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 1")},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if compacted {
		t.Fatalf("should not compact on turn 1")
	}

	_, err = ag.Run(context.Background(), axle.RunInput{
		SessionID: r1.SessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 2")},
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

func TestMidRunCompactorKeepsLiveTail(t *testing.T) {
	memFS := workspace.NewMemFS(map[string]string{"/a.md": "hello\n"})
	prov := &scriptCompactProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "seeded"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-r",
					Name:  "read",
					Input: json.RawMessage(`{"path":"/a.md"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openCompactHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: builtin.DefaultWorkspaceTools(memFS, nil)},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session: axle.SessionConfig{Store: store.NewMemoryStore(), Engine: session.NewCompactionEngine(
			session.WithTrigger(session.TriggerFunc(func(_ context.Context, s session.CompactState) (bool, string) {
				return s.StepsSinceLastCompact >= 2, "step_limit"
			})),
			session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
				return session.CompactOutput{Summary: "live-tail summary"}, nil
			})),
		)},
	}, 0, permission.NewModeChecker(permission.ModePermissive))
	if err != nil {
		t.Fatalf("axle.Open: %v", err)
	}
	r1, err := ag.Run(context.Background(), axle.RunInput{
		SessionID: "mid-run",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("seed history")},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{
		SessionID: r1.SessionID,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("keep this turn")},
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

type overflowTestErr struct{}

func (overflowTestErr) Error() string           { return "context overflow" }
func (overflowTestErr) IsContextOverflow() bool { return true }

type overflowOnceCompactProvider struct {
	calls int
}

func (p *overflowOnceCompactProvider) ID() string { return "ov" }
func (p *overflowOnceCompactProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	p.calls++
	if p.calls == 1 {
		return nil, overflowTestErr{}
	}
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "recovered after compact"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestReactiveContextOverflowCompactsAndRetries(t *testing.T) {
	prov := &overflowOnceCompactProvider{}
	compacted := false
	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session: axle.SessionConfig{Store: store.NewMemoryStore(), Engine: session.NewCompactionEngine(
			session.WithCompactor(session.CompactorFunc(func(_ context.Context, _ session.CompactState) (session.CompactOutput, error) {
				compacted = true
				return session.CompactOutput{Summary: "emergency summary"}, nil
			})),
		)},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		SessionID: "ov-sess",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("huge prompt")},
	})
	if err != nil {
		t.Fatalf("expected reactive compaction to recover, got error: %v", err)
	}
	if !compacted || prov.calls != 2 || res.Message.Text() != "recovered after compact" {
		t.Fatalf("compacted=%v calls=%d text=%q", compacted, prov.calls, res.Message.Text())
	}
}

type simpleOKProvider struct{}

func (simpleOKProvider) ID() string { return "ok" }
func (simpleOKProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	time.Sleep(5 * time.Millisecond)
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "ok"},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestSetAsyncCompactionConcurrentSafe(t *testing.T) {
	ag, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: simpleOKProvider{}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: store.NewMemoryStore(), Engine: session.NewCompactionEngine()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			ag.SetAsyncCompaction(i%2 == 0)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			_, _ = ag.Run(context.Background(), axle.RunInput{
				Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
			})
		}
	}()
	wg.Wait()
}
