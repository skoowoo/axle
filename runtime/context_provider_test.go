package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/skoowoo/axle/runtime"
)

func TestEventSinkLifecycleAndContextProviderPreservesCachePrefix(t *testing.T) {
	echoTool := runtime.NewFuncTool("ping", "ping tool", func(context.Context, struct{}) (string, error) {
		return "pong", nil
	}, runtime.FuncToolReadOnly())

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

	var order []runtime.EventType
	var stepEndMsgs []string
	ag, err := runtime.New(
		runtime.WithProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithTools(echoTool),
		runtime.WithInstructions("You are a Go security auditor. Always cite file and line numbers."),
		runtime.WithContextProvider(runtime.ContextProviderFunc(func(_ context.Context, st runtime.ContextState) (string, error) {
			return fmt.Sprintf("<memory step=%d>User prefers concise Chinese.</memory>", st.Step), nil
		})),
		runtime.WithEventSink(runtime.EventSinkFunc(func(ev runtime.Event) {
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
		SessionID:    sid,
		Blocks:       []runtime.ContentBlock{runtime.TextBlock("hello")},
		Instructions: "Limit answer to 2 bullets.",
	}); err != nil {
		t.Fatal(err)
	}

	if len(order) != 6 || order[0] != runtime.EventRunStart || order[len(order)-1] != runtime.EventRunEnd {
		t.Fatalf("unexpected lifecycle event order: %v", order)
	}
	if len(stepEndMsgs) != 2 || stepEndMsgs[1] != "hi" {
		t.Fatalf("unexpected EventStepEnd messages: %v", stepEndMsgs)
	}

	// 1. Instructions live at the front of StaticPrefix, and StaticPrefix
	// stays 100% byte-identical across steps even when ContextProvider output changes per step!
	sys0 := prov.reqs[0].System
	sys1 := prov.reqs[1].System
	if !strings.HasPrefix(sys0.StaticPrefix, "You are a Go security auditor. Always cite file and line numbers.") {
		t.Fatalf("unexpected StaticPrefix start: %q", sys0.StaticPrefix)
	}
	if sys0.StaticPrefix != sys1.StaticPrefix || sys0.DynamicSuffix != "" || sys1.DynamicSuffix != "" {
		t.Fatalf("SystemPrompt drifted across steps: step1=%+v step2=%+v", sys0, sys1)
	}

	// 2. Dynamic reminders must be attached as an ephemeral tail user message, NOT in SystemPrompt,
	// leaving Messages[0] byte-identical between Step 1 and Step 2!
	if prov.reqs[0].Messages[0].Text() != "hello" || prov.reqs[1].Messages[0].Text() != "hello" {
		t.Fatalf("persisted user message was mutated: step1=%q step2=%q", prov.reqs[0].Messages[0].Text(), prov.reqs[1].Messages[0].Text())
	}
	tail0 := prov.reqs[0].Messages[len(prov.reqs[0].Messages)-1]
	tail1 := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1]
	if isEph, _ := tail0.Meta["ephemeral"].(bool); !isEph || !strings.Contains(tail0.Text(), "<memory step=1>") || !strings.Contains(tail0.Text(), "Limit answer to 2 bullets.") {
		t.Fatalf("step 1 missing ephemeral reminder tail: %+v", tail0)
	}
	if isEph, _ := tail1.Meta["ephemeral"].(bool); !isEph || !strings.Contains(tail1.Text(), "<memory step=2>") {
		t.Fatalf("step 2 missing ephemeral reminder tail: %+v", tail1)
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

func TestDefaultPromptSectionsAreIndependentAndCustomizable(t *testing.T) {
	// Pure business agent without Cwd or workspace tools has neither Environment nor Discipline.
	secPure := runtime.DefaultPromptSections(runtime.PromptState{
		Instructions: "You are a support bot.",
		Tools:        []runtime.ToolSpec{{Name: "lookup_ticket"}},
	})
	if secPure.Environment != "" || secPure.Discipline != "" {
		t.Fatalf("expected empty Environment and Discipline, got env=%q disc=%q", secPure.Environment, secPure.Discipline)
	}

	// Environment depends ONLY on Cwd / ExtraAllowedDirs, regardless of registered tools.
	secEnvOnly := runtime.DefaultPromptSections(runtime.PromptState{
		Cwd:          "/workspace/app",
		Instructions: "You are a custom agent.",
		Tools:        []runtime.ToolSpec{{Name: "custom_tool"}},
	})
	if !strings.Contains(secEnvOnly.Environment, "/workspace/app") || secEnvOnly.Discipline != "" {
		t.Fatalf("Environment should be independent of built-in tools: env=%q disc=%q", secEnvOnly.Environment, secEnvOnly.Discipline)
	}

	// Discipline depends ONLY on built-in workspace tools, regardless of Cwd.
	secDiscOnly := runtime.DefaultPromptSections(runtime.PromptState{
		Instructions: "You are a Go reviewer.",
		Tools:        []runtime.ToolSpec{{Name: "read"}, {Name: "bash"}},
	})
	if secDiscOnly.Environment != "" || !strings.Contains(secDiscOnly.Discipline, "Explore files with read") {
		t.Fatalf("Discipline should be independent of Cwd: env=%q disc=%q", secDiscOnly.Environment, secDiscOnly.Discipline)
	}

	// Each section can be individually cleared before Join().
	secBoth := runtime.DefaultPromptSections(runtime.PromptState{
		Cwd:          "/repo/axle",
		Instructions: "You are a Go reviewer.",
		Tools:        []runtime.ToolSpec{{Name: "read"}, {Name: "bash"}},
	})
	secBoth.Discipline = ""
	joined := secBoth.Join()
	if strings.Contains(joined, "<workspace_discipline>") || !strings.Contains(joined, "/repo/axle") {
		t.Fatalf("expected custom section override to remove Discipline while keeping Environment: %q", joined)
	}
}
