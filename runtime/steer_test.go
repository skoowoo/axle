package runtime_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/compact"
	"github.com/skoowoo/axle/session/store"
	"github.com/skoowoo/axle/tool/dispatch"
)

type blockingTool struct {
	name      string
	readOnly  bool
	onStart   func()
	release   <-chan struct{}
	callCount atomic.Int32
}

func (b *blockingTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        b.name,
		ReadOnly:    b.readOnly,
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
}

func (b *blockingTool) Execute(_ context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	b.callCount.Add(1)
	if b.onStart != nil {
		b.onStart()
	}
	if b.release != nil {
		<-b.release
	}
	return runtime.ToolResult{ToolCallID: call.ID, Name: b.name, Content: "ran:" + b.name}, nil
}

func TestSteerInterruptSkipsRemainingSequentialTools(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	toolA := &blockingTool{
		name:    "mut_a",
		onStart: func() { close(started) },
		release: release,
	}
	toolB := &blockingTool{name: "mut_b"}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "mut_a", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c2", Name: "mut_b", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "redirected"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var steerEvents []runtime.Event
	var evMu sync.Mutex
	ag, err := runtime.New(
		runtime.WithSessionStore(store.NewEphemeralStore()),
		runtime.WithSessionEngine(compact.NewEngine()),
		runtime.WithLLMProvider(prov),
		runtime.WithToolDispatcher(dispatch.New()),
		runtime.WithTools(toolA, toolB),
		runtime.WithPermissionChecker(runtime.PermissionCheckerFunc(func(context.Context, runtime.ToolCall, runtime.ToolSpec) (runtime.PermissionDecision, error) {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		})),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventSteer {
				evMu.Lock()
				steerEvents = append(steerEvents, ev)
				evMu.Unlock()
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "steer-seq-session"
	done := make(chan *runtime.RunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, rerr := ag.Run(context.Background(), runtime.RunInput{
			SessionID: sid,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("run both")},
		})
		if rerr != nil {
			errCh <- rerr
			return
		}
		done <- res
	}()

	select {
	case <-started:
	case rerr := <-errCh:
		t.Fatalf("Run failed before tool started: %v", rerr)
	case res := <-done:
		t.Fatalf("Run finished before tool started: %+v", res)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for toolA to start")
	}
	if !ag.IsRunning(sid) {
		t.Fatalf("expected IsRunning(%q) == true during tool execution", sid)
	}
	if ok := ag.Steer(sid, runtime.TextBlock("abort mut_b and do X")); !ok {
		t.Fatalf("expected Steer to accept message during active run")
	}
	close(release)

	select {
	case rerr := <-errCh:
		t.Fatalf("Run failed: %v", rerr)
	case res := <-done:
		if res.Message.Text() != "redirected" || res.Steps != 2 {
			t.Fatalf("unexpected result: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run timed out")
	}

	if toolA.callCount.Load() != 1 {
		t.Fatalf("mut_a callCount = %d, want 1", toolA.callCount.Load())
	}
	if toolB.callCount.Load() != 0 {
		t.Fatalf("mut_b should have been skipped by steering, callCount = %d", toolB.callCount.Load())
	}
	if ag.IsRunning(sid) {
		t.Fatalf("expected IsRunning == false after Run finished")
	}
	if ag.Steer(sid, runtime.TextBlock("too late")) {
		t.Fatalf("expected Steer to return false after Run finished")
	}

	evMu.Lock()
	if len(steerEvents) != 1 || steerEvents[0].Status != string(runtime.SteerInterrupt) {
		t.Fatalf("expected 1 interrupt steer event, got %+v", steerEvents)
	}
	evMu.Unlock()

	// Verify step 2 request saw paired skipped result for c2 and the steered user message.
	msgs := prov.reqs[1].Messages
	var sawSkipped, sawSteer bool
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.ToolResult != nil && b.ToolResult.ToolCallID == "c2" && strings.Contains(b.ToolResult.Content, "skipped") {
				sawSkipped = true
			}
			if m.Role == runtime.RoleUser && strings.Contains(b.Text, "abort mut_b and do X") {
				sawSteer = true
			}
		}
	}
	if !sawSkipped || !sawSteer {
		t.Fatalf("step 2 missing skipped=%v or steer=%v in %+v", sawSkipped, sawSteer, msgs)
	}
}

type hookProvider struct {
	mu       sync.Mutex
	onStream func(call int, req runtime.ModelRequest)
	calls    int
	reqs     []runtime.ModelRequest
	replies  []string
}

func (p *hookProvider) ID() string { return "hook" }

func (p *hookProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	p.reqs = append(p.reqs, req)
	cb := p.onStream
	reply := "ok"
	if idx < len(p.replies) {
		reply = p.replies[idx]
	}
	p.mu.Unlock()
	if cb != nil {
		cb(idx, req)
	}
	return &sliceStream{evs: []runtime.ModelEvent{
		{Type: runtime.ModelEventTextDelta, Delta: reply},
		{Type: runtime.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestFollowUpRunsAfterTurnCompletion(t *testing.T) {
	const sid = "followup-session"
	var ag *runtime.Agent
	prov := &hookProvider{
		replies: []string{"first answer", "second answer"},
		onStream: func(call int, _ runtime.ModelRequest) {
			if call == 0 {
				if !ag.FollowUp(sid, runtime.TextBlock("follow up question")) {
					t.Errorf("FollowUp returned false during active run")
				}
			}
		},
	}

	var err error
	ag, err = newTestAgent(
		runtime.WithLLMProvider(prov),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("initial question")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 2 || res.Message.Text() != "second answer" {
		t.Fatalf("expected 2 steps with follow-up, got steps=%d text=%q", res.Steps, res.Message.Text())
	}
}

func TestSteerNoLostMessageRace(t *testing.T) {
	for iter := 0; iter < 30; iter++ {
		prov := &hookProvider{
			replies: []string{"r1", "r2"},
		}
		ag, err := newTestAgent(
			runtime.WithLLMProvider(prov),
		)
		if err != nil {
			t.Fatal(err)
		}
		sid := "race-session"
		accepted := make(chan bool, 1)
		go func() {
			// Race Steer directly against Run completion.
			accepted <- ag.Steer(sid, runtime.TextBlock("raced-steer"))
		}()
		res, err := ag.Run(context.Background(), runtime.RunInput{
			SessionID: sid,
			Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if <-accepted {
			if res.Steps < 2 {
				t.Fatalf("iter %d: Steer returned true but message was lost (steps=%d)", iter, res.Steps)
			}
		}
	}
}
