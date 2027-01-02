package tool_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

type stepEventsProvider struct {
	steps [][]runtime.ModelEvent
	idx   int
}

func (p *stepEventsProvider) ID() string { return "mock" }

func (p *stepEventsProvider) ListModels(context.Context) ([]runtime.ModelInfo, error) {
	return nil, nil
}

func (p *stepEventsProvider) Stream(_ context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	var evs []runtime.ModelEvent
	if p.idx < len(p.steps) {
		evs = p.steps[p.idx]
	}
	p.idx++
	return &stepEventsStream{evs: evs}, nil
}

type stepEventsStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *stepEventsStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}

func (s *stepEventsStream) Close() error { return nil }

type dynamicClassifierTool struct {
	name      string
	execFn    func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error)
	isROCheck func(call runtime.ToolCall) bool
}

func (d *dynamicClassifierTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{Name: d.name, Description: "dynamic test tool", ReadOnly: false}
}

func (d *dynamicClassifierTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	return d.execFn(ctx, call)
}

func (d *dynamicClassifierTool) IsReadOnlyCall(_ context.Context, call runtime.ToolCall) bool {
	if d.isROCheck == nil {
		return false
	}
	return d.isROCheck(call)
}

func TestDispatchToolsWaveConcurrencyAndDynamicReadOnlyClassifier(t *testing.T) {
	var (
		mu       sync.Mutex
		timeline []string
		wave1Hit atomic.Int32
		wave2Hit atomic.Int32
		wave1Go  = make(chan struct{})
		wave2Go  = make(chan struct{})
	)
	record := func(ev string) {
		mu.Lock()
		timeline = append(timeline, ev)
		mu.Unlock()
	}

	dynTool := &dynamicClassifierTool{
		name: "shell",
		isROCheck: func(call runtime.ToolCall) bool {
			return strings.Contains(string(call.Input), `"ro":true`)
		},
		execFn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			var in struct {
				ID   string `json:"id"`
				Wave int    `json:"wave"`
				RO   bool   `json:"ro"`
			}
			_ = json.Unmarshal(call.Input, &in)
			if in.RO && in.Wave == 1 {
				if wave1Hit.Add(1) == 2 {
					close(wave1Go)
				}
				select {
				case <-wave1Go:
				case <-time.After(2 * time.Second):
					return runtime.ToolResult{ToolCallID: call.ID, Name: "shell", Content: "wave1 did not run concurrently", IsError: true}, nil
				}
			}
			if in.RO && in.Wave == 2 {
				if wave2Hit.Add(1) == 2 {
					close(wave2Go)
				}
				select {
				case <-wave2Go:
				case <-time.After(2 * time.Second):
					return runtime.ToolResult{ToolCallID: call.ID, Name: "shell", Content: "wave2 did not run concurrently", IsError: true}, nil
				}
			}
			record(in.ID)
			return runtime.ToolResult{ToolCallID: call.ID, Name: "shell", Content: "ok:" + in.ID}, nil
		},
	}

	prov := &stepEventsProvider{
		steps: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "shell", Input: json.RawMessage(`{"id":"r1","wave":1,"ro":true}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "shell", Input: json.RawMessage(`{"id":"r2","wave":1,"ro":true}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c3", Name: "shell", Input: json.RawMessage(`{"id":"w1","wave":0,"ro":false}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c4", Name: "shell", Input: json.RawMessage(`{"id":"r3","wave":2,"ro":true}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c5", Name: "shell", Input: json.RawMessage(`{"id":"r4","wave":2,"ro":true}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "all done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{dynTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	}, runtime.PermissionCheckerFunc(func(_ context.Context, _ runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("go")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Message.Text() != "all done" {
		t.Fatalf("unexpected final text: %q", res.Message.Text())
	}

	// Verify wave 1 finished before write barrier w1, and w1 finished before wave 2.
	mu.Lock()
	defer mu.Unlock()
	if len(timeline) != 5 || timeline[2] != "w1" {
		t.Fatalf("expected w1 strictly between wave1 and wave2, got timeline=%v", timeline)
	}
}

type customSpecTool struct {
	spec   runtime.ToolSpec
	execFn func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error)
}

func (c *customSpecTool) Spec() runtime.ToolSpec { return c.spec }
func (c *customSpecTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	return c.execFn(ctx, call)
}

func TestDispatchTwoPhaseWaveAndConcurrencyTraits(t *testing.T) {
	// 1. Interactive tool (even with ReadOnly=true) MUST run exclusively (never concurrently).
	var activeInteractive atomic.Int32
	var interactiveRace atomic.Bool
	askTool := &customSpecTool{
		spec: runtime.ToolSpec{
			Name:        "ask_user",
			ReadOnly:    true,
			Annotations: runtime.ToolAnnotations{Interactive: true},
		},
		execFn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			if activeInteractive.Add(1) > 1 {
				interactiveRace.Store(true)
			}
			time.Sleep(25 * time.Millisecond)
			activeInteractive.Add(-1)
			return runtime.ToolResult{ToolCallID: call.ID, Name: "ask_user", Content: "answered"}, nil
		},
	}

	// 2. Non-ReadOnly tool with runtime.ToolConcurrencyParallel runs Phase 1 approval sequentially
	//    and Phase 2 execution concurrently.
	var activeApprovals atomic.Int32
	var approvalRace atomic.Bool
	var parallelHit atomic.Int32
	parallelGo := make(chan struct{})
	parallelMutTool := &customSpecTool{
		spec: runtime.ToolSpec{
			Name:        "net_subagent",
			ReadOnly:    false,
			Annotations: runtime.ToolAnnotations{SubAgent: true, Concurrency: runtime.ToolConcurrencyParallel},
		},
		execFn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			if parallelHit.Add(1) == 2 {
				close(parallelGo)
			}
			select {
			case <-parallelGo:
				return runtime.ToolResult{ToolCallID: call.ID, Name: "net_subagent", Content: "parallel-ok"}, nil
			case <-time.After(2 * time.Second):
				return runtime.ToolResult{ToolCallID: call.ID, Name: "net_subagent", Content: "did not run in parallel", IsError: true}, nil
			}
		},
	}

	prov := &stepEventsProvider{
		steps: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a1", Name: "ask_user", Input: json.RawMessage(`{"q":1}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a2", Name: "ask_user", Input: json.RawMessage(`{"q":2}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "net_subagent", Input: json.RawMessage(`{"task":"1"}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p2", Name: "net_subagent", Input: json.RawMessage(`{"task":"2"}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var approvedOrder []string
	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{askTool, parallelMutTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Permission: axle.PermissionConfig{Approver: runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, _ string) (bool, error) {
			if activeApprovals.Add(1) > 1 {
				approvalRace.Store(true)
			}
			time.Sleep(15 * time.Millisecond)
			approvedOrder = append(approvedOrder, call.ID)
			activeApprovals.Add(-1)
			return true, nil
		})},
	}, runtime.PermissionCheckerFunc(func(_ context.Context, _ runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if spec.Annotations.Interactive || spec.ReadOnly {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "needs approval"}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), axle.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("go")}})
	if err != nil || res.Message.Text() != "done" {
		t.Fatalf("Run failed: res=%+v err=%v", res, err)
	}
	if interactiveRace.Load() {
		t.Fatalf("interactive tools ran concurrently; expected exclusive barrier")
	}
	if approvalRace.Load() {
		t.Fatalf("approver was invoked concurrently during parallel wave; expected sequential Phase 1 admission")
	}
	if len(approvedOrder) != 2 || approvedOrder[0] != "p1" || approvedOrder[1] != "p2" {
		t.Fatalf("expected deterministic sequential approval [p1 p2], got %v", approvedOrder)
	}
}

func TestDispatchExemptsSubAgentAndInteractiveFromSingleToolTimeout(t *testing.T) {
	slowSub := &customSpecTool{
		spec: runtime.ToolSpec{
			Name:        "sub",
			ReadOnly:    true,
			Annotations: runtime.ToolAnnotations{SubAgent: true, Concurrency: runtime.ToolConcurrencyParallel},
		},
		execFn: func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			select {
			case <-time.After(60 * time.Millisecond):
				return runtime.ToolResult{ToolCallID: call.ID, Name: "sub", Content: "finished"}, nil
			case <-ctx.Done():
				return runtime.ToolResult{ToolCallID: call.ID, Name: "sub", Content: ctx.Err().Error(), IsError: true}, nil
			}
		},
	}
	slowRegular := &customSpecTool{
		spec: runtime.ToolSpec{Name: "regular", ReadOnly: true},
		execFn: func(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			select {
			case <-time.After(200 * time.Millisecond):
				return runtime.ToolResult{ToolCallID: call.ID, Name: "regular", Content: "too-late"}, nil
			case <-ctx.Done():
				return runtime.ToolResult{ToolCallID: call.ID, Name: "regular", Content: ctx.Err().Error(), IsError: true}, nil
			}
		},
	}

	prov := &stepEventsProvider{
		steps: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "s1", Name: "sub", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "r1", Name: "regular", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "ok"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var captured runtime.ToolResult
	var regResult runtime.ToolResult
	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{slowSub, slowRegular}, Timeout: 25 * time.Millisecond},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil {
				switch ev.ToolResult.ToolCallID {
				case "s1":
					captured = *ev.ToolResult
				case "r1":
					regResult = *ev.ToolResult
				}
			}
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("test")}}); err != nil {
		t.Fatal(err)
	}
	if captured.IsError || captured.Content != "finished" {
		t.Fatalf("expected subagent to be exempt from single-call toolTimeout, got %+v", captured)
	}
	if !regResult.IsError || !strings.Contains(regResult.Content, "deadline exceeded") {
		t.Fatalf("expected regular tool to hit toolTimeout, got %+v", regResult)
	}
}

func TestDispatchUnknownConcurrencyFailsClosedAndDefersQueuedToolStart(t *testing.T) {
	// 1. Unknown runtime.ToolConcurrency value on a ReadOnly tool must fail closed to Exclusive (serial).
	var activeUnknown atomic.Int32
	var unknownRace atomic.Bool
	unknownTool := &customSpecTool{
		spec: runtime.ToolSpec{
			Name:        "typo_tool",
			ReadOnly:    true,
			Annotations: runtime.ToolAnnotations{Concurrency: runtime.ToolConcurrency("parrallel")},
		},
		execFn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			if activeUnknown.Add(1) > 1 {
				unknownRace.Store(true)
			}
			time.Sleep(20 * time.Millisecond)
			activeUnknown.Add(-1)
			return runtime.ToolResult{ToolCallID: call.ID, Name: "typo_tool", Content: "ok"}, nil
		},
	}

	// 2. With MaxToolConcurrency=1, at most one queued parallel call may be between runtime.EventToolStart and runtime.EventToolEnd at a time.
	queuedTool := &customSpecTool{
		spec: runtime.ToolSpec{Name: "queued_ro", ReadOnly: true},
		execFn: func(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
			time.Sleep(25 * time.Millisecond)
			return runtime.ToolResult{ToolCallID: call.ID, Name: "queued_ro", Content: "ok"}, nil
		},
	}

	prov := &stepEventsProvider{
		steps: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "u1", Name: "typo_tool", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "u2", Name: "typo_tool", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "q1", Name: "queued_ro", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "q2", Name: "queued_ro", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var queuedInFlight atomic.Int32
	var queuedOverlap atomic.Bool
	ag, err := openDispatchHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{unknownTool, queuedTool}, MaxConcurrency: 1},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventToolStart && ev.ToolCall != nil && ev.ToolCall.Name == "queued_ro" {
				if queuedInFlight.Add(1) > 1 {
					queuedOverlap.Store(true)
				}
			}
			if ev.Type == runtime.EventToolEnd && ev.ToolResult != nil && ev.ToolResult.Name == "queued_ro" {
				queuedInFlight.Add(-1)
			}
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("go")}}); err != nil {
		t.Fatal(err)
	}
	if unknownRace.Load() {
		t.Fatalf("expected unknown runtime.ToolConcurrency value to fail closed to Exclusive")
	}
	if queuedOverlap.Load() {
		t.Fatalf("expected queued parallel tool to defer runtime.EventToolStart until semaphore slot is acquired")
	}
}

func openDispatchHarness(cfg axle.Config, checker runtime.PermissionChecker) (*axle.Harness, error) {
	h, err := axle.Open(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	if checker == nil {
		checker = runtime.PermissionCheckerFunc(tool.DefaultPermissionChecker)
	}
	h.SetPermissionChecker(checker)
	return h, nil
}

func TestDefaultOutputTruncatorUTF8AndHeadroom(t *testing.T) {
	cjk := strings.Repeat("中文日志测试内容", 6000)
	trunc := tool.DefaultOutputTruncator("bash", cjk)
	if !utf8.ValidString(trunc) {
		t.Fatalf("DefaultOutputTruncator produced invalid UTF-8")
	}
	if !strings.Contains(trunc, "bytes truncated") {
		t.Fatalf("expected truncation marker")
	}

	agshClipped := strings.Repeat("a", 24*1024) +
		"\n... [agsh: omitted 15955 bytes (total 48723 bytes, 1410 lines)] ...\n" +
		strings.Repeat("b", 8*1024) +
		"\n[cwd: /Users/example/project]"
	if got := tool.DefaultOutputTruncator("bash", agshClipped); got != agshClipped {
		t.Fatalf("expected 32 KiB agsh-clipped output to pass through without double truncation (len=%d -> %d)", len(agshClipped), len(got))
	}
}
