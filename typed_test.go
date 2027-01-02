package axle_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

type typedTestProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
}

func (p *typedTestProvider) ID() string { return "typed-test" }

func (p *typedTestProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	idx := len(p.reqs)
	p.reqs = append(p.reqs, req)
	var evs []runtime.ModelEvent
	if idx < len(p.turns) {
		evs = p.turns[idx]
	}
	return &typedSliceStream{evs: evs}, nil
}

type typedSliceStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *typedSliceStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}

func (s *typedSliceStream) Close() error { return nil }

func TestRunTypedAutoRepairsInvalidJSON(t *testing.T) {
	type Ticket struct {
		Priority string `json:"priority" jsonschema:"high, medium, or low"`
		Summary  string `json:"summary"`
	}

	prov := &typedTestProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "not json at all"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "```json\n{\"priority\":\"high\",\"summary\":\"DB timeout\"}\n```"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	h, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := axle.RunTyped[Ticket](context.Background(), h, axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("classify this incident")},
	}, axle.WithTypedValidator(func(tk Ticket) error {
		if tk.Priority != "high" && tk.Priority != "medium" && tk.Priority != "low" {
			return errors.New("invalid priority")
		}
		return nil
	}))
	if err != nil {
		t.Fatalf("RunTypedAgent: %v", err)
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
	prov := &typedTestProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "bad json"}, {Type: runtime.ModelEventDone, StopReason: "stop"}},
			{{Type: runtime.ModelEventTextDelta, Delta: `{"title":"Fixed"}`}, {Type: runtime.ModelEventDone, StopReason: "stop"}},
		},
	}
	memStore := store.NewMemoryStore()
	h, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Session:   axle.SessionConfig{Store: memStore},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := axle.RunTyped[Summary](context.Background(), h, axle.RunInput{
		SessionID: "ephemeral-check",
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("summarize incident #42")},
		NoPersist: true,
	})
	if err != nil {
		t.Fatalf("RunTypedAgent(NoPersist): %v", err)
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
	if recs, _ := memStore.Load(context.Background(), "ephemeral-check"); len(recs) != 0 {
		t.Fatalf("NoPersist must not write to configured session store, got %d records", len(recs))
	}
}

func TestRunTypedText(t *testing.T) {
	type Reply struct {
		Answer string `json:"answer"`
	}
	prov := &typedTestProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: `{"answer":"42"}`}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	h, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	res, err := axle.RunTypedText[Reply](context.Background(), h, "typed-text", "What is the answer?")
	if err != nil {
		t.Fatalf("RunTypedText: %v", err)
	}
	if res.Value.Answer != "42" {
		t.Fatalf("unexpected value: %+v", res.Value)
	}
	if res.Result.SessionID != "typed-text" {
		t.Fatalf("SessionID = %q, want typed-text", res.Result.SessionID)
	}
}

func TestRunTypedEnforcesDerivedJSONSchemaLocally(t *testing.T) {
	type Report struct {
		Title string `json:"title"`
		Score int    `json:"score"`
	}
	prov := &typedTestProvider{
		turns: [][]runtime.ModelEvent{
			// Valid JSON object, but missing required "score" field — must fail local schema validation and trigger repair.
			{{Type: runtime.ModelEventTextDelta, Delta: `{"title":"incomplete"}`}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: `{"title":"complete","score":95}`}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	h, err := axle.Open(context.Background(), axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	res, err := axle.RunTyped[Report](context.Background(), h, axle.RunInput{
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("score it")},
		NoPersist: true,
	})
	if err != nil {
		t.Fatalf("RunTyped: %v", err)
	}
	if len(prov.reqs) != 2 {
		t.Fatalf("expected local schema validation to trigger repair retry (2 model calls), got %d", len(prov.reqs))
	}
	if res.Value.Title != "complete" || res.Value.Score != 95 {
		t.Fatalf("unexpected decoded value: %+v", res.Value)
	}
}
