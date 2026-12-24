package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
)

type blockingTool struct {
	name      string
	readOnly  bool
	onStart   func()
	release   <-chan struct{}
	callCount atomic.Int32
}

func (b *blockingTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        b.name,
		ReadOnly:    b.readOnly,
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
}

func (b *blockingTool) Execute(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	b.callCount.Add(1)
	if b.onStart != nil {
		b.onStart()
	}
	if b.release != nil {
		<-b.release
	}
	return agent.ToolResult{ToolCallID: call.ID, Name: b.name, Content: "ran:" + b.name}, nil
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
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c1", Name: "mut_a", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c2", Name: "mut_b", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: agent.ModelEventTextDelta, Delta: "redirected"},
				{Type: agent.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var steerEvents []agent.Event
	var evMu sync.Mutex
	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithTools(toolA, toolB),
		agent.WithPermissionPolicy(permission.New(permission.ModeBypass)),
		agent.WithEventSink(agent.EventSinkFunc(func(ev agent.Event) {
			if ev.Type == agent.EventSteer {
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
	done := make(chan *agent.RunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, rerr := ag.Run(context.Background(), agent.RunInput{
			SessionID: sid,
			Blocks:    []agent.ContentBlock{agent.TextBlock("run both")},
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
	if ok := ag.Steer(sid, agent.TextBlock("abort mut_b and do X")); !ok {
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
	if ag.Steer(sid, agent.TextBlock("too late")) {
		t.Fatalf("expected Steer to return false after Run finished")
	}

	evMu.Lock()
	if len(steerEvents) != 1 || steerEvents[0].Status != string(agent.SteerInterrupt) {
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
			if m.Role == agent.RoleUser && strings.Contains(b.Text, "abort mut_b and do X") {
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
	onStream func(call int, req agent.ModelRequest)
	calls    int
	reqs     []agent.ModelRequest
	replies  []string
}

func (p *hookProvider) ID() string { return "hook" }

func (p *hookProvider) ListModels(_ context.Context) ([]agent.ModelInfo, error) {
	return []agent.ModelInfo{{ID: "hook/mock", Provider: "hook", Label: "Mock"}}, nil
}

func (p *hookProvider) Stream(_ context.Context, req agent.ModelRequest) (agent.ModelStream, error) {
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
	return &sliceStream{evs: []agent.ModelEvent{
		{Type: agent.ModelEventTextDelta, Delta: reply},
		{Type: agent.ModelEventDone, StopReason: "end_turn"},
	}}, nil
}

func TestFollowUpRunsAfterTurnCompletion(t *testing.T) {
	const sid = "followup-session"
	var ag *agent.Agent
	prov := &hookProvider{
		replies: []string{"first answer", "second answer"},
		onStream: func(call int, _ agent.ModelRequest) {
			if call == 0 {
				if !ag.FollowUp(sid, agent.TextBlock("follow up question")) {
					t.Errorf("FollowUp returned false during active run")
				}
			}
		},
	}

	var err error
	ag, err = agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), agent.RunInput{
		SessionID: sid,
		Blocks:    []agent.ContentBlock{agent.TextBlock("initial question")},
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
		ag, err := agent.New(
			agent.WithProvider(prov),
			agent.WithProjectContext(nil),
		)
		if err != nil {
			t.Fatal(err)
		}
		sid := "race-session"
		accepted := make(chan bool, 1)
		go func() {
			// Race Steer directly against Run completion.
			accepted <- ag.Steer(sid, agent.TextBlock("raced-steer"))
		}()
		res, err := ag.Run(context.Background(), agent.RunInput{
			SessionID: sid,
			Blocks:    []agent.ContentBlock{agent.TextBlock("hi")},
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
