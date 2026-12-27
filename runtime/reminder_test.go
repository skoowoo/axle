package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

func TestTurnAndStepRemindersPreserveCachePrefixAndLifetimes(t *testing.T) {
	echoTool := tool.NewFuncTool("ping", "ping tool", func(context.Context, struct{}) (string, error) {
		return "pong", nil
	}, tool.FuncToolReadOnly())

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 20, OutputTokens: 5}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "hi"},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 30, OutputTokens: 5}},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var turnCalls atomic.Int32
	var stepCalls atomic.Int32
	var order []runtime.EventType
	var stepEndMsgs []string
	ag, err := runtime.New(
		runtime.WithProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(echoTool),
		runtime.WithInstructions("You are a Go security auditor. Always cite file and line numbers."),
		runtime.WithTurnReminders(runtime.TurnReminderFunc(func(_ context.Context, st runtime.TurnState) (string, error) {
			turnCalls.Add(1)
			return "<memory>User prefers concise Chinese.</memory>", nil
		})),
		runtime.WithStepReminders(runtime.StepReminderFunc(func(_ context.Context, st runtime.StepState) (string, error) {
			stepCalls.Add(1)
			if st.Step == 1 {
				return fmt.Sprintf("<step_notice step=%d>one-shot step 1 notice</step_notice>", st.Step), nil
			}
			return "", nil
		})),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			switch ev.Type {
			case runtime.EventRunStart, runtime.EventStepStart, runtime.EventStepEnd, runtime.EventRunEnd:
				order = append(order, ev.Type)
				if ev.Type == runtime.EventStepEnd && ev.Message != nil {
					stepEndMsgs = append(stepEndMsgs, ev.Message.Text())
				}
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "cache-prefix-test"
	if _, err := ag.Run(context.Background(), runtime.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("hello")},
		Reminder:  "Limit answer to 2 bullets.",
	}); err != nil {
		t.Fatal(err)
	}

	if len(order) != 6 || order[0] != runtime.EventRunStart || order[len(order)-1] != runtime.EventRunEnd {
		t.Fatalf("unexpected lifecycle event order: %v", order)
	}
	if len(stepEndMsgs) != 2 || stepEndMsgs[1] != "hi" {
		t.Fatalf("unexpected EventStepEnd messages: %v", stepEndMsgs)
	}

	// TurnReminder must be invoked strictly once per turn; StepReminder once per step.
	if got := turnCalls.Load(); got != 1 {
		t.Fatalf("expected TurnReminder called once per turn, got %d", got)
	}
	if got := stepCalls.Load(); got != 2 {
		t.Fatalf("expected StepReminder called once per step (2), got %d", got)
	}

	// 1. Instructions live at the front of StaticPrefix, and StaticPrefix stays
	// 100% byte-identical across steps even when StepReminder output changes per step.
	sys0 := prov.reqs[0].System
	sys1 := prov.reqs[1].System
	if !strings.HasPrefix(sys0.StaticPrefix, "You are a Go security auditor. Always cite file and line numbers.") {
		t.Fatalf("unexpected StaticPrefix start: %q", sys0.StaticPrefix)
	}
	if sys0.StaticPrefix != sys1.StaticPrefix || sys0.DynamicSuffix != "" || sys1.DynamicSuffix != "" {
		t.Fatalf("SystemPrompt drifted across steps: step1=%+v step2=%+v", sys0, sys1)
	}

	// 2. Dynamic reminders are attached as an ephemeral tail user message, leaving
	// persisted Messages[0] byte-identical across steps.
	if prov.reqs[0].Messages[0].Text() != "hello" || prov.reqs[1].Messages[0].Text() != "hello" {
		t.Fatalf("persisted user message was mutated: step1=%q step2=%q", prov.reqs[0].Messages[0].Text(), prov.reqs[1].Messages[0].Text())
	}
	tail0 := prov.reqs[0].Messages[len(prov.reqs[0].Messages)-1]
	tail1 := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1]
	if isEph, _ := tail0.Meta["ephemeral"].(bool); !isEph {
		t.Fatalf("step 1 tail missing ephemeral meta: %+v", tail0)
	}
	for _, want := range []string{"Limit answer to 2 bullets.", "<memory>User prefers concise Chinese.</memory>", "one-shot step 1 notice"} {
		if !strings.Contains(tail0.Text(), want) {
			t.Fatalf("step 1 reminder missing %q:\n%s", want, tail0.Text())
		}
	}
	// On Step 2: TurnReminder + RunInput.Reminder stay active automatically, while
	// the single-step StepReminder from Step 1 is gone.
	if isEph, _ := tail1.Meta["ephemeral"].(bool); !isEph {
		t.Fatalf("step 2 tail missing ephemeral meta: %+v", tail1)
	}
	for _, want := range []string{"Limit answer to 2 bullets.", "<memory>User prefers concise Chinese.</memory>"} {
		if !strings.Contains(tail1.Text(), want) {
			t.Fatalf("step 2 reminder missing turn-wide content %q:\n%s", want, tail1.Text())
		}
	}
	if strings.Contains(tail1.Text(), "one-shot step 1 notice") {
		t.Fatalf("step 1 transient StepReminder leaked into step 2:\n%s", tail1.Text())
	}

	// 3. Ephemeral reminders must NEVER be persisted to SessionStore.
	recs, err := ag.LoadSession(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Message != nil && strings.Contains(r.Message.Text(), "<system-reminder>") {
			t.Fatalf("ephemeral <system-reminder> leaked into persisted session: %+v", r.Message)
		}
	}
}
