package agent_test

import (
	"context"
	"errors"
	"testing"

	"github.com/skoowoo/axle/agent"
)

func TestRunTypedAutoRepairsInvalidJSON(t *testing.T) {
	type Ticket struct {
		Priority string `json:"priority" jsonschema:"high, medium, or low"`
		Summary  string `json:"summary"`
	}

	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{{Type: agent.ModelEventTextDelta, Delta: "not json at all"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
			{{Type: agent.ModelEventTextDelta, Delta: "```json\n{\"priority\":\"high\",\"summary\":\"DB timeout\"}\n```"}, {Type: agent.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
	)
	if err != nil {
		t.Fatal(err)
	}

	res, err := agent.RunTyped[Ticket](context.Background(), ag, agent.RunInput{
		Blocks: []agent.ContentBlock{agent.TextBlock("classify this incident")},
	}, agent.WithTypedValidator(func(tk Ticket) error {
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
