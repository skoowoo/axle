package policy_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/policy"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

type policyScriptStream struct {
	evs []runtime.ModelEvent
	pos int
}

func (s *policyScriptStream) Next() (runtime.ModelEvent, error) {
	if s.pos >= len(s.evs) {
		return runtime.ModelEvent{}, io.EOF
	}
	ev := s.evs[s.pos]
	s.pos++
	return ev, nil
}
func (s *policyScriptStream) Close() error { return nil }

type policyScriptProvider struct {
	turns [][]runtime.ModelEvent
	reqs  []runtime.ModelRequest
	idx   int
}

func (p *policyScriptProvider) ID() string { return "policy-script" }
func (p *policyScriptProvider) Stream(_ context.Context, req runtime.ModelRequest) (runtime.ModelStream, error) {
	p.reqs = append(p.reqs, req)
	var evs []runtime.ModelEvent
	if p.idx < len(p.turns) {
		evs = p.turns[p.idx]
	}
	p.idx++
	return &policyScriptStream{evs: evs}, nil
}

func openPolicyHarness(cfg axle.Config, checker runtime.PermissionChecker) (*axle.Harness, error) {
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

func TestPolicyRepeatFailAndTokenBudgetGuardrails(t *testing.T) {
	failTool := tool.NewFunc("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", errors.New("connection refused")
	}, tool.WithReadOnly())

	makeCall := func(id string) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: id, Name: "broken", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}
	}
	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{makeCall("c1"), makeCall("c2"), makeCall("c3")},
	}
	ag, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{failTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(64), policy.RepeatFail(2))},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("retry")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopRepeatFail || res.Steps != 2 {
		t.Fatalf("expected repeat_fail at step 2, got stopReason=%q steps=%d", res.StopReason, res.Steps)
	}

	// Token budget test.
	prov2 := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "t1", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 600, OutputTokens: 500}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "should not reach"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag2, _ := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov2},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{failTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(64), policy.MaxTotalTokens(1000))},
	}, nil)
	res2, err := ag2.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("budget")},
	})
	if err != nil {
		t.Fatalf("Run budget: %v", err)
	}
	if res2.StopReason != runtime.StopTokenBudget || res2.Steps != 1 {
		t.Fatalf("expected token_budget after step 1, got stopReason=%q steps=%d", res2.StopReason, res2.Steps)
	}

	// DefaultPolicies enforces default RepeatFail(3).
	prov3 := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{makeCall("z1"), makeCall("z2"), makeCall("z3")},
	}
	ag3, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov3},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{failTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.DefaultPolicies()},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res3, err := ag3.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("retry")},
	})
	if err != nil {
		t.Fatalf("Run defaults: %v", err)
	}
	if res3.StopReason != runtime.StopRepeatFail || res3.Steps != 3 {
		t.Fatalf("DefaultPolicies must trigger repeat_fail at 3, got stopReason=%q steps=%d", res3.StopReason, res3.Steps)
	}
}

func TestMaxStepsWrapUpReminder(t *testing.T) {
	noopTool := tool.NewFunc("noop", "no-op", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "1", Name: "noop", Input: json.RawMessage(`{}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "2", Name: "noop", Input: json.RawMessage(`{}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "3", Name: "noop", Input: json.RawMessage(`{}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "Final wrapped-up review."}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{noopTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(4), policy.RepeatFail(3))},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("review")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopEndTurn || res.Steps != 4 {
		t.Fatalf("expected clean wrap-up at step 4, got stop=%q steps=%d", res.StopReason, res.Steps)
	}
	if len(prov.reqs) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(prov.reqs))
	}
	lastMsgText := func(req runtime.ModelRequest) string {
		if len(req.Messages) == 0 {
			return ""
		}
		return req.Messages[len(req.Messages)-1].Text()
	}
	if strings.Contains(lastMsgText(prov.reqs[0]), "Step budget notice") || strings.Contains(lastMsgText(prov.reqs[1]), "Step budget notice") {
		t.Fatalf("steps 1-2 should not inject step budget notice")
	}
	if !strings.Contains(lastMsgText(prov.reqs[2]), "step 3 of 4") {
		t.Fatalf("step 3 missing penultimate budget notice, got: %q", lastMsgText(prov.reqs[2]))
	}
	if !strings.Contains(lastMsgText(prov.reqs[3]), "final step (4 of 4)") {
		t.Fatalf("step 4 missing final budget notice, got: %q", lastMsgText(prov.reqs[3]))
	}
	if !strings.Contains(lastMsgText(prov.reqs[0]), "Run state: step 1 of 4 (3 remaining).") {
		t.Fatalf("step 1 missing loop state reminder, got: %q", lastMsgText(prov.reqs[0]))
	}
	if strings.Contains(lastMsgText(prov.reqs[0]), "Last step:") {
		t.Fatalf("step 1 should not include last-step stats, got: %q", lastMsgText(prov.reqs[0]))
	}
	if !strings.Contains(lastMsgText(prov.reqs[1]), "Last step: 1 tool call, 0 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("step 2 missing last-step stats, got: %q", lastMsgText(prov.reqs[1]))
	}
	if prov.reqs[0].System.StaticPrefix != prov.reqs[3].System.StaticPrefix || len(prov.reqs[0].Tools) != len(prov.reqs[3].Tools) {
		t.Fatalf("step budget notice must not mutate StaticPrefix or Tools")
	}
}

func TestLoopStateReminderIgnoresPreviousTurnTools(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "first"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "second"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{peek}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "loop-state-turn"
	if _, err := ag.Run(context.Background(), axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("first turn")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("second turn")},
	}); err != nil {
		t.Fatal(err)
	}
	got := prov.reqs[2].Messages[len(prov.reqs[2].Messages)-1].Text()
	if strings.Contains(got, "Last step:") {
		t.Fatalf("new turn must not inherit previous last-step stats, got %q", got)
	}
	if !strings.Contains(got, "Run state: step 1 of 8 (7 remaining).") {
		t.Fatalf("new turn missing fresh run state, got %q", got)
	}
}

func TestLoopStateReminderReportsParallelBudget(t *testing.T) {
	readTool := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	writeTool := tool.NewFunc("poke", "exclusive poke", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	})

	t.Run("parallel reads", func(t *testing.T) {
		prov := &policyScriptProvider{
			turns: [][]runtime.ModelEvent{
				{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b", Name: "peek", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				},
				{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			},
		}
		ag, err := openPolicyHarness(axle.Config{
			Model:     axle.ModelConfig{LLMProvider: prov},
			Tools:     axle.ToolsConfig{Static: []runtime.Tool{readTool}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ag.Run(context.Background(), axle.RunInput{
			Blocks: []runtime.ContentBlock{runtime.TextBlock("peek twice")},
		}); err != nil {
			t.Fatal(err)
		}
		got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
		if !strings.Contains(got, "Last step: 2 tool calls, 0 errors, parallel used 2 of 8 budget.") {
			t.Fatalf("parallel last-step reminder = %q", got)
		}
		if prov.reqs[0].System.StaticPrefix != prov.reqs[1].System.StaticPrefix {
			t.Fatal("loop state reminder must not mutate StaticPrefix")
		}
	})

	t.Run("exclusive barrier", func(t *testing.T) {
		prov := &policyScriptProvider{
			turns: [][]runtime.ModelEvent{
				{
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "poke", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b", Name: "poke", Input: json.RawMessage(`{}`)}},
					{Type: runtime.ModelEventDone, StopReason: "tool_use"},
				},
				{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			},
		}
		ag, err := openPolicyHarness(axle.Config{
			Model:     axle.ModelConfig{LLMProvider: prov},
			Tools:     axle.ToolsConfig{Static: []runtime.Tool{writeTool}},
			Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
			Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))},
		}, permission.NewModeChecker(permission.ModePermissive))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ag.Run(context.Background(), axle.RunInput{
			Blocks: []runtime.ContentBlock{runtime.TextBlock("poke twice")},
		}); err != nil {
			t.Fatal(err)
		}
		got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
		if !strings.Contains(got, "Last step: 2 tool calls, 0 errors, parallel used 1 of 8 budget.") {
			t.Fatalf("serial last-step reminder = %q", got)
		}
	})
}

func TestPolicyGuardsPreserveRepeatFailWarningAndSubAgentTokenBudget(t *testing.T) {
	failTool := tool.NewFunc("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", errors.New("boom")
	}, tool.WithReadOnly())
	makeCall := func(id string) []runtime.ModelEvent {
		return []runtime.ModelEvent{
			{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: id, Name: "broken", Input: json.RawMessage(`{}`)}},
			{Type: runtime.ModelEventDone, StopReason: "tool_use"},
		}
	}
	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{makeCall("c1"), makeCall("c2"), makeCall("c3")},
	}
	ag, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{failTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(append(policy.DefaultGuards(), policy.MaxTotalTokens(100_000))...)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("run")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopRepeatFail || res.Steps != 3 {
		t.Fatalf("expected StopRepeatFail at step 3, got stopReason=%q steps=%d", res.StopReason, res.Steps)
	}
	if len(prov.reqs) < 3 {
		t.Fatalf("expected 3 requests, got %d", len(prov.reqs))
	}
	thirdTail := prov.reqs[2].Messages[len(prov.reqs[2].Messages)-1].Text()
	if !strings.Contains(thirdTail, "Failure repetition notice") {
		t.Fatalf("expected repeat-fail warning reminder before 3rd attempt, got: %q", thirdTail)
	}

	// MaxTotalTokens guard enforces live sub-agent token budget via SharedBudget.
	ping := tool.NewFunc("ping", "ping", func(context.Context, struct{}) (string, error) {
		return "pong", nil
	}, tool.WithReadOnly())
	subProv := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "s1", Name: "ping", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 600, OutputTokens: 100}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "should not reach step 2"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subTool, err := axle.NewSubAgentTool(axle.SubAgentConfig{
		Name:             "worker",
		Description:      "work",
		LLMProvider:      subProv,
		Tools:            []runtime.Tool{ping},
		DisableWorkspace: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parentProv := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "p1", Name: "worker", Input: json.RawMessage(`{"task":"go"}`)}},
				{Type: runtime.ModelEventUsage, Usage: &runtime.Usage{InputTokens: 100, OutputTokens: 20}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "parent step 2"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	parentAg, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: parentProv},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{subTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies: axle.PolicyConfig{Chain: policy.WithGuards(
			policy.MaxSteps(10),
			policy.MaxTotalTokens(500),
		)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pRes, err := parentAg.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("delegate")},
	})
	if err != nil {
		t.Fatalf("parent Run: %v", err)
	}
	if pRes.StopReason != runtime.StopTokenBudget {
		t.Fatalf("expected parent StopTokenBudget, got %q", pRes.StopReason)
	}
	if len(subProv.reqs) != 1 {
		t.Fatalf("expected sub-agent to stop live after 1 step once parent token budget was exceeded, got %d requests", len(subProv.reqs))
	}
}

func TestLoopStateReminderClearsLastStepAfterNoToolFollowUp(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())

	var ag *axle.Harness
	const sid = "followup-clears-last-step"
	step2Seen := false
	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "intermediate"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "final"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	var err error
	ag, err = openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{peek}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))},
		Sinks: []runtime.EventSink{runtime.EventSinkFunc(func(ev runtime.Event) {
			if ev.Type == runtime.EventStepStart && ev.Step == 2 && !step2Seen {
				step2Seen = true
				ag.FollowUp(sid, runtime.TextBlock("one more thing"))
			}
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), axle.RunInput{
		SessionID: sid,
		Blocks:    []runtime.ContentBlock{runtime.TextBlock("start")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 3 || len(prov.reqs) != 3 {
		t.Fatalf("expected 3 steps/requests, got steps=%d reqs=%d", res.Steps, len(prov.reqs))
	}
	step2Tail := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
	if !strings.Contains(step2Tail, "Last step: 1 tool call, 0 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("step 2 missing last-step stats, got %q", step2Tail)
	}
	step3Tail := prov.reqs[2].Messages[len(prov.reqs[2].Messages)-1].Text()
	if strings.Contains(step3Tail, "Last step:") {
		t.Fatalf("step 3 after no-tool follow-up must clear stale Last step stats, got %q", step3Tail)
	}
}

func TestLoopStateReminderReportsActualAdmittedParallelism(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct {
		Allow bool `json:"allow"`
	}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())

	checker := runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
		if strings.Contains(string(call.Input), `"allow":true`) {
			return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
		}
		return runtime.PermissionDecision{Action: runtime.PermissionDeny, Reason: "blocked"}, nil
	})

	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "a", Name: "peek", Input: json.RawMessage(`{"allow":false}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "b", Name: "peek", Input: json.RawMessage(`{"allow":true}`)}},
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c", Name: "peek", Input: json.RawMessage(`{"allow":false}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{{Type: runtime.ModelEventTextDelta, Delta: "done"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{peek}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(8), policy.RepeatFail(3))},
	}, checker)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("peek three")},
	}); err != nil {
		t.Fatal(err)
	}
	got := prov.reqs[1].Messages[len(prov.reqs[1].Messages)-1].Text()
	if !strings.Contains(got, "Last step: 3 tool calls, 2 errors, parallel used 1 of 8 budget.") {
		t.Fatalf("expected actual admitted parallelism 1 of 8, got %q", got)
	}
}

func TestSubAgentWrapUpSkipsStepRemindersAndRetryNotices(t *testing.T) {
	failTool := tool.NewFunc("broken", "always fails", func(context.Context, struct{}) (string, error) {
		return "", errors.New("boom")
	}, tool.WithReadOnly())

	var stepReminderCalls atomic.Int32
	subProv := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f1", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f2", Name: "broken", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "partial wrap-up"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	subAg, err := openPolicyHarness(axle.Config{
		Model: axle.ModelConfig{LLMProvider: subProv},
		Prompt: axle.PromptConfig{StepReminders: []runtime.Reminder{runtime.ReminderFunc(func(_ context.Context, st runtime.ReminderState) (string, error) {
			stepReminderCalls.Add(1)
			return "host-step-notice", nil
		})}},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{failTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: []runtime.Policy{policy.MaxSteps(2), policy.RepeatFail(3), policy.WrapUp(), policy.Notices()}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := subAg.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("try broken")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != runtime.StopMaxSteps {
		t.Fatalf("expected StopMaxSteps, got %q", res.StopReason)
	}
	if len(subProv.reqs) != 3 {
		t.Fatalf("expected 3 sub-agent calls (2 steps + 1 wrap-up), got %d", len(subProv.reqs))
	}
	if got := stepReminderCalls.Load(); got != 2 {
		t.Fatalf("wrap-up must not invoke host StepReminders; expected 2 calls, got %d", got)
	}
	wrapTail := subProv.reqs[2].Messages[len(subProv.reqs[2].Messages)-1].Text()
	for _, want := range []string{
		"Run state: final wrap-up (step limit 2 reached).",
		"Step limit reached. Tools are now disabled.",
	} {
		if !strings.Contains(wrapTail, want) {
			t.Fatalf("wrap-up reminder missing %q:\n%s", want, wrapTail)
		}
	}
	for _, unwanted := range []string{
		"host-step-notice",
		"Failure repetition notice:",
		"Consecutive failure notice:",
		"Step budget notice:",
	} {
		if strings.Contains(wrapTail, unwanted) {
			t.Fatalf("wrap-up reminder must not contain %q:\n%s", unwanted, wrapTail)
		}
	}
}

func TestPolicyBudgetsPickTightestMaxSteps(t *testing.T) {
	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventTextDelta, Delta: "ok"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}
	ag, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(10), policy.MaxSteps(4))},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("hi")},
	}); err != nil {
		t.Fatal(err)
	}
	got := prov.reqs[0].Messages[len(prov.reqs[0].Messages)-1].Text()
	if !strings.Contains(got, "Run state: step 1 of 4 (3 remaining).") {
		t.Fatalf("expected tightest budget 4, got %q", got)
	}
}

type cancelOnSecondCallProvider struct {
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (p *cancelOnSecondCallProvider) ID() string { return "cancel-wrap" }

func (p *cancelOnSecondCallProvider) Stream(ctx context.Context, _ runtime.ModelRequest) (runtime.ModelStream, error) {
	if p.calls.Add(1) == 1 {
		return &policyScriptStream{
			evs: []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "c1", Name: "peek", Input: json.RawMessage(`{}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
		}, nil
	}
	p.cancel()
	return nil, ctx.Err()
}

func TestSubAgentWrapUpPropagatesContextCancellation(t *testing.T) {
	peek := tool.NewFunc("peek", "read-only peek", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	}, tool.WithReadOnly())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prov := &cancelOnSecondCallProvider{cancel: cancel}
	ag, err := openPolicyHarness(axle.Config{
		Model:     axle.ModelConfig{LLMProvider: prov},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{peek}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: []runtime.Policy{policy.MaxSteps(1), policy.RepeatFail(3), policy.WrapUp(), policy.Notices()}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(ctx, axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("work")},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got res=%+v err=%v", res, err)
	}
	if res == nil || res.StopReason != runtime.StopCancelled {
		t.Fatalf("expected StopCancelled, got %+v", res)
	}
}

func TestPolicyRepeatFailLimitWarningReminder(t *testing.T) {
	failTool := tool.NewFunc("flaky", "always fails", func(context.Context, struct {
		X int `json:"x"`
	}) (string, error) {
		return "", errors.New("boom")
	}, tool.WithReadOnly())

	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f1", Name: "flaky", Input: json.RawMessage(`{"x":1}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f2", Name: "flaky", Input: json.RawMessage(`{"x":1}`)}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: runtime.ModelEventTextDelta, Delta: "changed approach"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	var capturedReqs []runtime.ModelRequest
	ag, err := openPolicyHarness(axle.Config{
		Model: axle.ModelConfig{LLMProvider: prov, Model: "mock/test", Middlewares: []runtime.ModelMiddleware{func(next runtime.Model) runtime.Model {
			return runtime.ModelFunc(func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
				capturedReqs = append(capturedReqs, req)
				return next.Generate(ctx, req)
			})
		}}},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{failTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.WithGuards(policy.MaxSteps(64), policy.RepeatFail(3))},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), axle.RunInput{
		Blocks: []runtime.ContentBlock{runtime.TextBlock("try")},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != runtime.StopEndTurn {
		t.Fatalf("expected StopEndTurn, got %s", res.StopReason)
	}
	if len(capturedReqs) != 3 {
		t.Fatalf("expected 3 model calls, got %d", len(capturedReqs))
	}

	// Step 3 request should carry the repeat-fail warning after 2 identical failures (limit 3).
	lastMsg := capturedReqs[2].Messages[len(capturedReqs[2].Messages)-1]
	if !strings.Contains(lastMsg.Text(), "Failure repetition notice: the exact same failing tool call has failed 2 consecutive times") {
		t.Fatalf("step 3 reminder missing repeat-fail warning:\n%s", lastMsg.Text())
	}
}

func TestPolicyConsecutiveToolErrorsGentleReminder(t *testing.T) {
	failTool := tool.NewFunc("flaky", "always fails", func(context.Context, struct {
		X int `json:"x"`
	}) (string, error) {
		return "", errors.New("still broken")
	}, tool.WithReadOnly())

	prov := &policyScriptProvider{
		turns: [][]runtime.ModelEvent{
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f1", Name: "flaky", Input: json.RawMessage(`{"x":1}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f2", Name: "flaky", Input: json.RawMessage(`{"x":2}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{ID: "f3", Name: "flaky", Input: json.RawMessage(`{"x":3}`)}}, {Type: runtime.ModelEventDone, StopReason: "tool_use"}},
			{{Type: runtime.ModelEventTextDelta, Delta: "switched approach"}, {Type: runtime.ModelEventDone, StopReason: "end_turn"}},
		},
	}

	var capturedReqs []runtime.ModelRequest
	ag, err := openPolicyHarness(axle.Config{
		Model: axle.ModelConfig{LLMProvider: prov, Model: "mock/test", Middlewares: []runtime.ModelMiddleware{func(next runtime.Model) runtime.Model {
			return runtime.ModelFunc(func(ctx context.Context, req runtime.ModelRequest) (runtime.ModelResponse, error) {
				capturedReqs = append(capturedReqs, req)
				return next.Generate(ctx, req)
			})
		}}},
		Tools:     axle.ToolsConfig{Static: []runtime.Tool{failTool}},
		Workspace: axle.WorkspaceConfig{DisableWorkspace: true},
		Policies:  axle.PolicyConfig{Chain: policy.DefaultPolicies()},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.Run(context.Background(), axle.RunInput{Blocks: []runtime.ContentBlock{runtime.TextBlock("fix")}})
	if err != nil || res.StopReason != runtime.StopEndTurn {
		t.Fatalf("expected clean end_turn, got res=%+v err=%v", res, err)
	}
	step4Msg := capturedReqs[3].Messages[len(capturedReqs[3].Messages)-1].Text()
	if !strings.Contains(step4Msg, "Consecutive failure notice: tool calls have failed 3 steps in a row") {
		t.Fatalf("expected consecutive failure reminder on step 4, got:\n%s", step4Msg)
	}
}
