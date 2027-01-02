package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

type overflowErr struct{}

func (overflowErr) Error() string                { return "prompt too long" }
func (overflowErr) ErrorKind() runtime.ErrorKind { return runtime.ErrKindContextOverflow }
func (overflowErr) Retryable() bool              { return false }

func TestBareMetalModelOnlyRun(t *testing.T) {
	model := runtime.ModelFunc(func(_ context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
		if len(req.Messages) != 1 || req.Messages[0].Text() != "hello" {
			t.Fatalf("unexpected messages: %+v", req.Messages)
		}
		return runtime.ModelResponse{
			Message: runtime.Message{
				Role:   runtime.RoleAssistant,
				Blocks: []runtime.ContentBlock{runtime.TextBlock("world")},
			},
			Usage:      runtime.Usage{InputTokens: 10, OutputTokens: 5},
			StopReason: runtime.StopEndTurn,
		}, nil
	})

	var events []runtime.EventType
	ctx := runtime.WithRunContext(context.Background(), runtime.RunInfo{RunID: "r1", SessionID: "s1"}, runtime.EventSinkFunc(func(ev runtime.Event) {
		events = append(events, ev.Type)
	}))

	res, err := runtime.Run(ctx, runtime.Deps{Model: model}, runtime.RunInput{
		SessionID: "s1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hello")},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.Message.Text() != "world" || res.StopReason != runtime.StopEndTurn || res.Steps != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	wantEvents := []runtime.EventType{runtime.EventRunStart, runtime.EventStepStart, runtime.EventStepEnd, runtime.EventRunEnd}
	if len(events) != len(wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	for i := range wantEvents {
		if events[i] != wantEvents[i] {
			t.Fatalf("event[%d] = %s, want %s", i, events[i], wantEvents[i])
		}
	}
}

type fakeCompactingConv struct {
	msgs        []runtime.Message
	shrinkCalls int
	prefixSeen  int
}

func (c *fakeCompactingConv) Messages(context.Context) ([]runtime.Message, error) {
	out := make([]runtime.Message, len(c.msgs))
	copy(out, c.msgs)
	return out, nil
}
func (c *fakeCompactingConv) Append(_ context.Context, msgs ...runtime.Message) error {
	c.msgs = append(c.msgs, msgs...)
	return nil
}
func (c *fakeCompactingConv) MaybeCompact(context.Context, runtime.Usage) (runtime.Usage, error) {
	return runtime.Usage{}, nil
}
func (c *fakeCompactingConv) Shrink(context.Context, string) (bool, runtime.Usage, error) {
	c.shrinkCalls++
	return true, runtime.Usage{InputTokens: 3, OutputTokens: 2}, nil
}
func (c *fakeCompactingConv) ObserveStep(runtime.SystemPrompt, []runtime.ToolSpec, runtime.Usage) {
	c.prefixSeen++
}

func TestReactiveOverflowShrinkRetriesOnce(t *testing.T) {
	conv := &fakeCompactingConv{}
	calls := 0
	model := runtime.ModelFunc(func(_ context.Context, _ runtime.ModelRequest) (runtime.ModelResponse, error) {
		calls++
		if calls == 1 {
			return runtime.ModelResponse{}, overflowErr{}
		}
		return runtime.ModelResponse{
			Message:    runtime.Message{Role: runtime.RoleAssistant, Blocks: []runtime.ContentBlock{runtime.TextBlock("ok")}},
			Usage:      runtime.Usage{InputTokens: 5, OutputTokens: 2},
			StopReason: runtime.StopEndTurn,
		}, nil
	})

	res, err := runtime.Run(context.Background(), runtime.Deps{Model: model, Conversation: conv}, runtime.RunInput{
		SessionID: "s1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if calls != 2 || conv.shrinkCalls != 1 {
		t.Fatalf("calls=%d shrinkCalls=%d, want 2 and 1", calls, conv.shrinkCalls)
	}
	if res.TotalUsage.Total() != 12 {
		t.Fatalf("expected rolled up compaction+model usage 12, got %d", res.TotalUsage.Total())
	}
}

func TestCancelEmitsStopCancelledWithoutEventError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var gotErrorEvent bool
	var endReason runtime.StopReason
	ctx = runtime.WithRunContext(ctx, runtime.RunInfo{RunID: "r1", SessionID: "s1"}, runtime.EventSinkFunc(func(ev runtime.Event) {
		if ev.Type == runtime.EventError {
			gotErrorEvent = true
		}
		if ev.Type == runtime.EventRunEnd {
			endReason = ev.StopReason
		}
	}))
	model := runtime.ModelFunc(func(_ context.Context, _ runtime.ModelRequest) (runtime.ModelResponse, error) {
		cancel()
		return runtime.ModelResponse{}, context.Canceled
	})

	res, err := runtime.Run(ctx, runtime.Deps{Model: model}, runtime.RunInput{
		SessionID: "s1",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hi")},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if gotErrorEvent {
		t.Fatalf("cancelled run should not emit EventError")
	}
	if endReason != runtime.StopCancelled || res.StopReason != runtime.StopCancelled {
		t.Fatalf("stopReason = %s / %s, want cancelled", endReason, res.StopReason)
	}
}
