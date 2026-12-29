package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
)

func TestRunTypedAutoRepairsInvalidJSON(t *testing.T) {
	type Ticket struct {
		Priority string `json:"priority" jsonschema:"high, medium, or low"`
		Summary  string `json:"summary"`
	}

	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "not json at all"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "```json\n{\"priority\":\"high\",\"summary\":\"DB timeout\"}\n```"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := runtime.RunTyped[Ticket](context.Background(), ag, runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("classify this incident")},
	}, runtime.WithTypedValidator(func(tk Ticket) error {
		if tk.Priority != "high" && tk.Priority != "medium" && tk.Priority != "low" {
			return errors.New("invalid priority")
		}
		return nil
	}))
	if err != nil {
		t.Fatalf("RunTyped: %v", err)
	}
	if res.Value.Priority != "high" || res.Value.Summary != "DB timeout" {
		t.Fatalf("unexpected typed value: %+v", res.Value)
	}
	if len(prov.reqs) != 2 || prov.reqs[0].ResponseFormat == nil {
		t.Fatalf("expected 2 requests with ResponseFormat set, got %d", len(prov.reqs))
	}
}

func TestRunTypedNoPersistPreservesHistoryAcrossRepair(t *testing.T) {
	type Summary struct {
		Title string `json:"title"`
	}
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "bad json"}, {Type: runtime.ModelEventDone, StopReason: "stop"}},
			{{Type: runtime.ModelEventTextDelta, Delta: `{"title":"Fixed"}`}, {Type: runtime.ModelEventDone, StopReason: "stop"}},
		},
	}
	store := session.NewMemoryStore()
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithSessionStore(store),
		runtime.WithProjectContext(nil),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := runtime.RunTyped[Summary](context.Background(), ag, runtime.RunInput{
		SessionID: "ephemeral-check",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("summarize incident #42")},
		NoPersist: true,
	})
	if err != nil {
		t.Fatalf("RunTyped(NoPersist): %v", err)
	}
	if res.Value.Title != "Fixed" {
		t.Fatalf("unexpected value: %+v", res.Value)
	}
	if res.Result.StopReason != runtime.StopEndTurn {
		t.Fatalf("expected normalized StopEndTurn, got %q", res.Result.StopReason)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("expected 2 model calls, got %d", len(prov.reqs))
	}
	// Repair request must retain the original user message in history, while ag.sessions stays untouched.
	foundOrig := false
	for _, m := range prov.reqs[1].Messages {
		if m.Role == runtime.RoleUser && m.Text() == "summarize incident #42" {
			foundOrig = true
			break
		}
	}
	if !foundOrig {
		t.Fatalf("repair turn lost original prompt under NoPersist: %+v", prov.reqs[1].Messages)
	}
	if recs, _ := store.Load(context.Background(), "ephemeral-check"); len(recs) != 0 {
		t.Fatalf("NoPersist must not write to configured session store, got %d records", len(recs))
	}
}

func TestNormalizeModelStopReasonAndRunEndMessage(t *testing.T) {
	prov := &scriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "partial"}, {Type: runtime.ModelEventDone, StopReason: "length"}},
		},
	}
	var endEv *runtime.Event
	ag, err := runtime.New(
		runtime.WithLLMProvider(prov),
		runtime.WithProjectContext(nil),
		runtime.WithEventSinks(runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventRunEnd {
				cp := ev
				endEv = &cp
			}
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), runtime.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hello")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopMaxTokens {
		t.Fatalf("expected OpenAI 'length' normalized to %q, got %q", runtime.StopMaxTokens, res.StopReason)
	}
	if endEv == nil || endEv.Message == nil || endEv.Message.Text() != "partial" {
		t.Fatalf("expected EventRunEnd to carry final assistant message, got %+v", endEv)
	}
}
