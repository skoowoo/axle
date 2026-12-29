package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/tool"
	"github.com/skoowoo/axle/workspace"
)

type scriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *scriptProvider) ID() string { return "script" }

func (p *scriptProvider) ListModels(_ context.Context) ([]runtime.ModelInfo, error) {
	return []runtime.ModelInfo{{ID: "script/mock", Provider: "script", Label: "Mock"}}, nil
}

func (p *scriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &sliceStream{evs: evs}, nil
}

type sliceStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *sliceStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}

func (s *sliceStream) Close() error { return nil }

func TestAgentToolLoopAndMemFS(t *testing.T) {
	memFS := workspace.NewMemFS(map[string]string{
		"/notes/todo.md": "hello world\n",
	})
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-1",
					Name:  "edit",
					Input: json.RawMessage(`{"path":"/notes/todo.md","old_text":"world","new_text":"axle"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "Updated todo.md."},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 100, OutputTokens: 20}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var locations []runtime.Location
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithModel("script/mock"),
		runtime.WithTools(tool.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModePermissive)),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil {
				locations = append(locations, ev.ToolResult.Locations...)
			}
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("replace world with axle")},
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
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "first reply"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "second reply"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	compacted := false
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithSessionStore(store),
		runtime.WithCompactTrigger(runtime.CompactTriggerFunc(func(_ context.Context, s runtime.CompactState) (bool, string) {
			return s.StepsSinceLastCompact >= 1, "step_limit"
		})),
		runtime.WithCompactor(runtime.CompactorFunc(func(_ context.Context, _ runtime.CompactState) (runtime.CompactOutput, error) {
			compacted = true
			return runtime.CompactOutput{Summary: "custom compacted state"}, nil
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	r1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "session-1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("turn 1")},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if compacted {
		t.Fatalf("should not compact on turn 1")
	}

	_, err = ag.Run(context.Background(), runtime.RunInput{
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

func TestPermissionCheckerReadOnlyDeniesWrite(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-w",
					Name:  "write",
					Input: json.RawMessage(`{"path":"/a.md","content":"nope"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "denied"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(tool.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeReadOnly)),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("write file")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(memFS.Snapshot()) != 0 {
		t.Fatalf("expected no files written in read-only mode")
	}
}

func TestConcurrentReadOnlyBatch(t *testing.T) {
	memFS := workspace.NewMemFS(map[string]string{
		"/llmprovider/presets.go": "func NewDeepSeek() {}\n",
		"/llmprovider/router.go":  "type Router struct{}\n",
	})
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-r1",
					Name:  "read",
					Input: json.RawMessage(`{"path":"/llmprovider/presets.go"}`),
				}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-r2",
					Name:  "read",
					Input: json.RawMessage(`{"path":"/llmprovider/router.go"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "found"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var toolResults []runtime.ToolResult
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(tool.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil {
				toolResults = append(toolResults, *ev.ToolResult)
			}
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("find presets")},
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
	memFS := workspace.NewMemFS(map[string]string{"/a.md": "hello\n"})
	prov := &scriptProvider{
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
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(tool.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModePermissive)),
		runtime.WithCompactTrigger(runtime.CompactTriggerFunc(func(_ context.Context, s runtime.CompactState) (bool, string) {
			return s.StepsSinceLastCompact >= 2, "step_limit"
		})),
		runtime.WithCompactor(runtime.CompactorFunc(func(_ context.Context, _ runtime.CompactState) (runtime.CompactOutput, error) {
			return runtime.CompactOutput{Summary: "live-tail summary"}, nil
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	r1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "mid-run",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("seed history")},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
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

func TestDefaultPermissionCheckerDeniesMutatingTools(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-w",
					Name:  "write",
					Input: json.RawMessage(`{"path":"/a.md","content":"nope"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "denied"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(tool.DefaultWorkspaceTools(memFS, nil)...),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("write file")},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(memFS.Snapshot()) != 0 {
		t.Fatalf("expected default permission to block writes")
	}
}

func TestApproverErrorFailsRun(t *testing.T) {
	memFS := workspace.NewMemFS(nil)
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID:    "tc-w",
					Name:  "write",
					Input: json.RawMessage(`{"path":"/a.md","content":"nope"}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "should not run"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(tool.DefaultWorkspaceTools(memFS, nil)...),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
		runtime.WithApprover(runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) {
			return false, errors.New("approval required for write; re-run with --permission-mode bypass")
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("write file")},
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
	// Core runtime.New performs no implicit disk reads unless a ProjectContextSource is supplied.
	provNoDisk := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	agPure, err := runtime.New(
		runtime.WithLLMProvider(provNoDisk),
		runtime.WithCwd(dir),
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

	// Explicit workspace.ProjectContextSource loads AGENTS.md.
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithCwd(dir),
		runtime.WithProjectContext(prompt.ProjectContextSource()),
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

type flakyRetryProvider struct {
	attempts int
}

func (p *flakyRetryProvider) ID() string { return "flaky" }
func (p *flakyRetryProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p *flakyRetryProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	p.attempts++
	if p.attempts == 1 {
		return nil, errors.New("429 rate limited")
	}
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: "recovered"},
		{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 50, OutputTokens: 10}},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestEventRunIDRetryStatusAndNoStreamingNoise(t *testing.T) {
	var events []runtime.Event
	ag, err := runtime.New(
		runtime.WithLLMProvider(&flakyRetryProvider{}),
		runtime.WithRetryPolicy(runtime.RetryPolicyFunc(func(attempt int, err error) runtime.RetryDecision {
			return runtime.RetryDecision{Retry: attempt == 0, Delay: time.Millisecond}
		})),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			events = append(events, ev)
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
		Meta:   map[string]any{"trace": "t1"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.RunID == "" {
		t.Fatal("expected non-empty RunResult.RunID")
	}

	var sawRetryStatus, sawStepEnd, sawUsage bool
	for _, ev := range events {
		if ev.RunID != res.RunID {
			t.Fatalf("event %s had RunID=%q, want %q", ev.Type, ev.RunID, res.RunID)
		}
		if ev.Type == runtime.EventStatus {
			if ev.Status == "streaming" {
				t.Fatalf("unexpected noisy EventStatus streaming event: %+v", ev)
			}
			if strings.Contains(ev.Status, "retrying") {
				sawRetryStatus = true
			}
		}
		if ev.Type == runtime.EventStepEnd {
			sawStepEnd = true
		}
		if ev.Type == runtime.EventUsage {
			sawUsage = true
		}
	}
	if !sawRetryStatus || !sawStepEnd || !sawUsage {
		t.Fatalf("expected retry status (%v), step end (%v), and usage (%v)", sawRetryStatus, sawStepEnd, sawUsage)
	}
}

func TestEventEmitDoesNotBlockAcrossConcurrentSessions(t *testing.T) {
	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	doneB := make(chan struct{})

	ag, err := runtime.New(
		runtime.WithLLMProvider(&scriptProvider{
			turns: [][]runtime.ModelEvent{
				{{Type: runtime.ModelEventTextDelta, Delta: "a"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
				{{Type: runtime.ModelEventTextDelta, Delta: "b"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			},
		}),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.SessionID == "sess-a" && ev.Type == runtime.EventRunStart {
				close(startedA)
				<-releaseA
			}
			if ev.SessionID == "sess-b" && ev.Type == runtime.EventRunEnd {
				close(doneB)
			}
		})),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	doneA := make(chan error, 1)
	go func() {
		_, err := ag.Run(context.Background(), runtime.RunInput{
			SessionID: "sess-a",
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("slow")},
		})
		doneA <- err
	}()
	<-startedA

	// Session B must finish completely while Session A's sink is still blocked.
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "sess-b",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("fast")},
	}); err != nil {
		t.Fatalf("sess-b Run: %v", err)
	}
	select {
	case <-doneB:
	case <-time.After(time.Second):
		t.Fatal("sess-b was blocked by sess-a's EventSink")
	}
	close(releaseA)
	if err := <-doneA; err != nil {
		t.Fatalf("sess-a Run: %v", err)
	}
}

type classifiedTestErr struct {
	kind      runtime.ErrorKind
	retryable bool
	msg       string
}

func (e classifiedTestErr) Error() string                { return e.msg }
func (e classifiedTestErr) ErrorKind() runtime.ErrorKind { return e.kind }
func (e classifiedTestErr) Retryable() bool              { return e.retryable }

type failingProvider struct{ err error }

func (p failingProvider) ID() string { return "failing" }
func (p failingProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}
func (p failingProvider) Stream(context.Context, runtime.ModelRequest) (runtime.ModelStream, error) {
	return nil, p.err
}

func TestPerRunSinkApproverRunInfoAndClassifiedError(t *testing.T) {
	var seenInfo runtime.RunInfo
	var seenOK bool
	inspectTool := tool.NewFunc("inspect_ctx", "Inspect RunInfo", func(ctx context.Context, _ struct{}) (string, error) {
		seenInfo, seenOK = runtime.RunInfoFromContext(ctx)
		return "ok", nil
	})

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "inspect_ctx", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "interactive-ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "inspect_ctx", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "pulse-denied"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(inspectTool),
		runtime.WithPermissionChecker(permission.NewModeChecker(permission.ModeSupervised)),
		runtime.WithApprover(runtime.ApproverFunc(func(context.Context, runtime.ToolCall, string) (bool, error) {
			return true, nil // default interactive approver allows
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Interactive turn with per-run Sink receives events & RunInfoFromContext sees RunID/SessionID/Meta.
	var run1Events []runtime.Event
	res1, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-runinfo",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("run 1")},
		Meta:      map[string]any{"channel": "desktop"},
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			run1Events = append(run1Events, ev)
		}),
	})
	if err != nil || res1.StopReason != runtime.StopEndTurn {
		t.Fatalf("run 1 failed: res=%+v err=%v", res1, err)
	}
	if !seenOK || seenInfo.RunID != res1.RunID || seenInfo.SessionID != "s-runinfo" || seenInfo.Meta["channel"] != "desktop" {
		t.Fatalf("unexpected RunInfoFromContext: ok=%v info=%+v", seenOK, seenInfo)
	}
	if len(run1Events) == 0 {
		t.Fatal("expected per-run Sink to receive events")
	}

	// 2. Unattended turn on the SAME Agent using RunInput.Approver = DenyApprover() denies tool without hitting run1Sink.
	prevRun1Count := len(run1Events)
	var run2Events []runtime.Event
	res2, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-runinfo",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("pulse")},
		Approver:  runtime.DenyApprover(),
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			run2Events = append(run2Events, ev)
		}),
	})
	if err != nil || res2.StopReason != runtime.StopEndTurn {
		t.Fatalf("run 2 failed: res=%+v err=%v", res2, err)
	}
	if len(run1Events) != prevRun1Count {
		t.Fatalf("run 1 Sink leaked into run 2: before=%d after=%d", prevRun1Count, len(run1Events))
	}
	toolDenied := false
	for _, ev := range run2Events {
		if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil && ev.ToolResult.IsError {
			toolDenied = true
		}
	}
	if !toolDenied {
		t.Fatalf("expected DenyApprover override to block tool in run 2, events=%+v", run2Events)
	}

	// 3. SetLLMProvider swaps LLM provider hot and EventError emits typed ErrorKind & Retryable.
	ag.SetLLMProvider(failingProvider{err: classifiedTestErr{kind: runtime.ErrKindAuth, retryable: false, msg: "invalid token"}})
	var errEv *runtime.Event
	res3, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-err",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("fail")},
		Sink: runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventError {
				cp := ev
				errEv = &cp
			}
		}),
	})
	if err == nil || res3.StopReason != runtime.StopError {
		t.Fatalf("expected auth error failure, got res=%+v err=%v", res3, err)
	}
	if errEv == nil || errEv.ErrorKind != runtime.ErrKindAuth || errEv.Retryable {
		t.Fatalf("expected typed ErrorKind=auth Retryable=false on EventError, got %+v", errEv)
	}
}

func TestReasoningEffortNormalizationAndDefault(t *testing.T) {
	wantLevels := []runtime.ReasoningEffort{
		runtime.ReasoningNone,
		runtime.ReasoningLow,
		runtime.ReasoningMedium,
		runtime.ReasoningHigh,
		runtime.ReasoningMax,
	}
	gotLevels := runtime.ReasoningEfforts()
	if len(gotLevels) != len(wantLevels) {
		t.Fatalf("ReasoningEfforts() = %v, want %v", gotLevels, wantLevels)
	}
	for i := range wantLevels {
		if gotLevels[i] != wantLevels[i] {
			t.Fatalf("ReasoningEfforts()[%d] = %q, want %q", i, gotLevels[i], wantLevels[i])
		}
		if parsed, ok := runtime.ParseReasoningEffort(" " + strings.ToUpper(string(wantLevels[i])) + " "); !ok || parsed != wantLevels[i] {
			t.Fatalf("ParseReasoningEffort(%q) = (%q, %v)", wantLevels[i], parsed, ok)
		}
	}
	for _, bad := range []string{"", "default", "off", "minimal", "xhigh", "turbo"} {
		if _, ok := runtime.ParseReasoningEffort(bad); ok {
			t.Fatalf("expected ParseReasoningEffort(%q) to fail", bad)
		}
		if norm := runtime.NormalizeReasoningEffort(runtime.ReasoningEffort(bad)); norm != runtime.ReasoningMedium {
			t.Fatalf("NormalizeReasoningEffort(%q) = %q, want medium", bad, norm)
		}
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "a"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "b"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "c"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(runtime.WithLLMProvider(prov))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("1")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("2")}, Reasoning: runtime.ReasoningNone}); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("3")}, Reasoning: runtime.ReasoningMax}); err != nil {
		t.Fatal(err)
	}
	wantSeen := []runtime.ReasoningEffort{runtime.ReasoningMedium, runtime.ReasoningNone, runtime.ReasoningMax}
	if len(prov.reqs) != len(wantSeen) {
		t.Fatalf("reqs = %d, want %d", len(prov.reqs), len(wantSeen))
	}
	for i := range wantSeen {
		if prov.reqs[i].Reasoning != wantSeen[i] {
			t.Fatalf("req[%d].Reasoning = %q, want %q", i, prov.reqs[i].Reasoning, wantSeen[i])
		}
	}
}

func TestPermissionFailClosedOnPassAndUnknownAction(t *testing.T) {
	// 1. ComposePermissionCheckers with all-Pass policies must return PermissionAsk (fail-closed without approver).
	composed := runtime.ComposePermissionCheckers(
		runtime.PermissionCheckerFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
			return runtime.PermissionDecision{Action: runtime.PermissionPass}, nil
		}),
	)
	dec, err := composed.Evaluate(context.Background(), runtime.ToolCall{Name: "write"}, runtime.ToolSpec{Name: "write"})
	if err != nil || dec.Action != runtime.PermissionAsk {
		t.Fatalf("expected all-Pass ComposePermissionCheckers to return Ask, got dec=%+v err=%v", dec, err)
	}

	// 2. Dispatch must fail closed on zero-value PermissionPass and unknown invalid actions.
	for _, tc := range []struct {
		name   string
		action runtime.PermissionAction
	}{
		{name: "empty_pass", action: runtime.PermissionPass},
		{name: "unknown_typo", action: runtime.PermissionAction("alloww")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executed := false
			customTool := tool.NewFunc("danger", "test danger tool", func(context.Context, struct{}) (string, error) {
				executed = true
				return "ran", nil
			})
			prov := &scriptProvider{
				turns: [][]runtime.ModelEvent{
					{
						{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-1", Name: "danger", Input: json.RawMessage(`{}`)}},
						{Type: runtime.ModelEventDone, StopReason: "tool_use"},
					},
					{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
				},
			}
			ag, err := runtime.New(
				runtime.WithLLMProvider(prov),
				runtime.WithTools(customTool),
				runtime.WithPermissionChecker(runtime.PermissionCheckerFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
					return runtime.PermissionDecision{Action: tc.action}, nil
				})),
			)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("go")}}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if executed {
				t.Fatalf("tool executed unexpectedly for action %q (fail-open bug)", tc.action)
			}
		})
	}
}

func TestZeroDefaultLimitsAndContextWindowReset(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(runtime.WithLLMProvider(prov))
	if err != nil {
		t.Fatal(err)
	}
	if got := ag.ContextWindow(); got != 0 {
		t.Fatalf("default ContextWindow = %d, want 0", got)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatal(err)
	}
	if len(prov.reqs) != 1 {
		t.Fatalf("reqs = %d, want 1", len(prov.reqs))
	}
	if prov.reqs[0].MaxTokens != 0 {
		t.Fatalf("default ModelRequest.MaxTokens = %d, want 0", prov.reqs[0].MaxTokens)
	}

	ag.SetContextWindow(128_000)
	if got := ag.ContextWindow(); got != 128_000 {
		t.Fatalf("ContextWindow after set = %d, want 128000", got)
	}
	ag.SetContextWindow(0)
	if got := ag.ContextWindow(); got != 0 {
		t.Fatalf("ContextWindow after reset to 0 = %d, want 0", got)
	}
	ag.SetContextWindow(-100)
	if got := ag.ContextWindow(); got != 0 {
		t.Fatalf("ContextWindow after negative set = %d, want 0", got)
	}
}

func TestDefaultApproverIsDenyApprover(t *testing.T) {
	executed := false
	customTool := tool.NewFunc("danger", "test danger tool", func(context.Context, struct{}) (string, error) {
		executed = true
		return "ran", nil
	})
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "tc-1", Name: "danger", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithTools(customTool),
		runtime.WithPermissionChecker(runtime.PermissionCheckerFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
			return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "needs approval"}, nil
		})),
		runtime.WithModelInterceptors(func(next runtime.StreamFunc) runtime.StreamFunc {
			return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
				ap, ok := runtime.RunApproverFromContext(ctx)
				if !ok {
					t.Fatal("expected default Approver on run context")
				}
				allowed, aerr := ap.Approve(ctx, runtime.ToolCall{Name: "danger"}, "needs approval")
				if aerr != nil || allowed {
					t.Fatalf("default Approver must deny Ask, allowed=%v err=%v", allowed, aerr)
				}
				return next(ctx, req)
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("go")}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if executed {
		t.Fatal("default Approver must fail closed and skip the tool")
	}
}

func TestRunApproverFromContextUsesEffectiveApprover(t *testing.T) {
	defaultApprover := runtime.DenyApprover()
	override := runtime.SuspendApprover()
	var sawDefault, sawOverride bool

	prov := &scriptProvider{turns: [][]runtime.ModelEvent{
		{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		},
		{
			{Type: runtime.ModelEventTextDelta, Delta: "ok"},
			{Type: runtime.ModelEventDone, StopReason: "end_turn"},
		},
	}}
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithModel("script/mock"),
		runtime.WithApprover(defaultApprover),
		runtime.WithModelInterceptors(func(next runtime.StreamFunc) runtime.StreamFunc {
			return func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
				ap, ok := runtime.RunApproverFromContext(ctx)
				if !ok {
					t.Fatal("expected effective Approver on run context")
				}
				if runtime.IsSuspendApprover(ap) {
					sawOverride = true
				} else {
					sawDefault = true
				}
				return next(ctx, req)
			}
		}),
	)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-approver-default",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatalf("default run: %v", err)
	}
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: "s-approver-override",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
		Approver:  override,
	}); err != nil {
		t.Fatalf("override run: %v", err)
	}
	if !sawDefault || !sawOverride {
		t.Fatalf("expected default and override Approver on context, default=%v override=%v", sawDefault, sawOverride)
	}
}
