package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/session"
)

type funcTool struct {
	name     string
	readOnly bool
	fn       func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error)
}

func (f *funcTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        f.name,
		ReadOnly:    f.readOnly,
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
}

func (f *funcTool) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	return f.fn(ctx, call)
}

func TestSuspendAndResumeApprovalAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()

	var readCalls, deployCalls, notifyCalls atomic.Int32
	makeTools := func() []agent.Tool {
		return []agent.Tool{
			&funcTool{
				name:     "read_info",
				readOnly: true,
				fn: func(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
					readCalls.Add(1)
					return agent.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "status=ok"}, nil
				},
			},
			&funcTool{
				name: "deploy",
				fn: func(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
					deployCalls.Add(1)
					return agent.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "deployed v2"}, nil
				},
			},
			&funcTool{
				name: "notify",
				fn: func(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
					notifyCalls.Add(1)
					return agent.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "notified team"}, nil
				},
			},
		}
	}

	pol, err := permission.NewRulePolicy(permission.New(permission.ModeSafe), storeDir,
		permission.AllowTools("read_info", "notify"),
		permission.AskTools("deploy requires human signoff", "deploy"),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Process 1: runs read_info, then suspends on deploy approval before notify runs.
	prov1 := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c1", Name: "read_info", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c2", Name: "deploy", Input: json.RawMessage(`{"version":"v2"}`)}},
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "c3", Name: "notify", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
		},
	}

	store1, err := session.NewJSONLStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	ag1, err := agent.New(
		agent.WithProvider(prov1),
		agent.WithProjectContext(nil),
		agent.WithSessionStore(store1),
		agent.WithTools(makeTools()...),
		agent.WithPermissionPolicy(pol),
		agent.WithApprover(agent.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "cross-proc-suspend"
	res1, err := ag1.Run(ctx, agent.RunInput{
		SessionID: sid,
		Blocks:    []agent.ContentBlock{agent.TextBlock("deploy v2 and notify")},
	})
	if err != nil {
		t.Fatalf("Run returned unexpected error on suspend: %v", err)
	}
	if res1.StopReason != "suspended" || res1.Suspended == nil {
		t.Fatalf("expected suspended result, got %+v", res1)
	}
	if res1.Suspended.Kind != agent.SuspendKindApproval || res1.Suspended.ToolCall.Name != "deploy" {
		t.Fatalf("unexpected PendingAction: %+v", res1.Suspended)
	}
	if readCalls.Load() != 1 || deployCalls.Load() != 0 || notifyCalls.Load() != 0 {
		t.Fatalf("unexpected call counts before resume: read=%d deploy=%d notify=%d", readCalls.Load(), deployCalls.Load(), notifyCalls.Load())
	}

	// Calling Run while suspended must be rejected cleanly.
	if _, err := ag1.Run(ctx, agent.RunInput{
		SessionID: sid,
		Blocks:    []agent.ContentBlock{agent.TextBlock("another prompt")},
	}); !errors.Is(err, agent.ErrSessionSuspended) {
		t.Fatalf("expected ErrSessionSuspended, got %v", err)
	}

	// Process 2: brand new Agent instance reading the exact same JSONL store on disk!
	prov2 := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventTextDelta, Delta: "Release v2 deployed and team notified."},
				{Type: agent.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}
	store2, err := session.NewJSONLStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	ag2, err := agent.New(
		agent.WithProvider(prov2),
		agent.WithProjectContext(nil),
		agent.WithSessionStore(store2),
		agent.WithTools(makeTools()...),
		agent.WithPermissionPolicy(pol),
		agent.WithApprover(agent.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	pending, err := ag2.PendingAction(ctx, sid)
	if err != nil || pending == nil || pending.Token != res1.Suspended.Token {
		t.Fatalf("Process 2 PendingAction mismatch: pending=%+v err=%v", pending, err)
	}

	// Wrong token must fail.
	approved := true
	if _, err := ag2.Resume(ctx, agent.ResumeInput{
		SessionID: sid,
		Token:     "wrong-token",
		Approved:  &approved,
	}); !errors.Is(err, agent.ErrInvalidResumeToken) {
		t.Fatalf("expected ErrInvalidResumeToken, got %v", err)
	}

	// Valid resume completes deploy + remaining notify without re-running read_info.
	res2, err := ag2.Resume(ctx, agent.ResumeInput{
		SessionID: sid,
		Token:     pending.Token,
		Approved:  &approved,
	})
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if res2.StopReason != "end_turn" || res2.Message.Text() != "Release v2 deployed and team notified." {
		t.Fatalf("unexpected resume result: %+v", res2)
	}
	if readCalls.Load() != 1 || deployCalls.Load() != 1 || notifyCalls.Load() != 1 {
		t.Fatalf("unexpected call counts after resume: read=%d deploy=%d notify=%d", readCalls.Load(), deployCalls.Load(), notifyCalls.Load())
	}

	// Verify tool results sent to model preserved original call order [c1, c2, c3].
	var order []string
	for _, m := range prov2.reqs[0].Messages {
		if m.Role == agent.RoleTool {
			for _, b := range m.Blocks {
				if b.ToolResult != nil {
					order = append(order, b.ToolResult.ToolCallID+":"+b.ToolResult.Content)
				}
			}
		}
	}
	wantOrder := "c1:status=ok,c2:deployed v2,c3:notified team"
	if got := strings.Join(order, ","); got != wantOrder {
		t.Fatalf("RoleTool order = %q, want %q", got, wantOrder)
	}

	// Replay with the same token must fail idempotently.
	if _, err := ag2.Resume(ctx, agent.ResumeInput{
		SessionID: sid,
		Token:     pending.Token,
		Approved:  &approved,
	}); !errors.Is(err, agent.ErrNoPendingAction) {
		t.Fatalf("expected ErrNoPendingAction on replay, got %v", err)
	}
}

func TestSuspendApprovalRejectedContinuesConversation(t *testing.T) {
	ctx := context.Background()
	var ran atomic.Int32
	delTool := &funcTool{
		name: "delete_db",
		fn: func(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
			ran.Add(1)
			return agent.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "deleted"}, nil
		},
	}

	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "d1", Name: "delete_db", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: agent.ModelEventTextDelta, Delta: "Understood, skipping deletion."},
				{Type: agent.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithTools(delTool),
		agent.WithPermissionPolicy(permission.New(permission.ModeSafe)),
		agent.WithApprover(agent.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	res1, err := ag.Run(ctx, agent.RunInput{
		SessionID: "reject-sess",
		Blocks:    []agent.ContentBlock{agent.TextBlock("delete the staging db")},
	})
	if err != nil || res1.Suspended == nil {
		t.Fatalf("expected suspension, res=%+v err=%v", res1, err)
	}

	denied := false
	res2, err := ag.Resume(ctx, agent.ResumeInput{
		SessionID:    "reject-sess",
		Token:        res1.Suspended.Token,
		Approved:     &denied,
		RejectReason: "wait until Monday",
	})
	if err != nil {
		t.Fatalf("Resume reject failed: %v", err)
	}
	if ran.Load() != 0 {
		t.Fatalf("rejected tool should not have executed")
	}
	if res2.Message.Text() != "Understood, skipping deletion." {
		t.Fatalf("unexpected response: %q", res2.Message.Text())
	}
}

func TestTwoStageApprovalThenAsyncToolSuspend(t *testing.T) {
	ctx := context.Background()
	ciTool := &funcTool{
		name: "trigger_ci",
		fn: func(_ context.Context, _ agent.ToolCall) (agent.ToolResult, error) {
			return agent.ToolResult{}, agent.Suspend("waiting for CI webhook", map[string]any{"jobId": "job-42"})
		},
	}

	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "ci-1", Name: "trigger_ci", Input: json.RawMessage(`{"branch":"main"}`)}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: agent.ModelEventTextDelta, Delta: "CI build passed!"},
				{Type: agent.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithTools(ciTool),
		agent.WithPermissionPolicy(permission.New(permission.ModeSafe)),
		agent.WithApprover(agent.SuspendApprover()),
	)
	if err != nil {
		t.Fatal(err)
	}

	// Stage 1: suspends for human approval.
	res1, err := ag.Run(ctx, agent.RunInput{
		SessionID: "two-stage",
		Blocks:    []agent.ContentBlock{agent.TextBlock("run CI on main")},
	})
	if err != nil || res1.Suspended == nil || res1.Suspended.Kind != agent.SuspendKindApproval {
		t.Fatalf("stage 1 expected approval suspend, got res=%+v err=%v", res1, err)
	}

	// Stage 2: human approves -> tool runs and suspends awaiting async webhook!
	approved := true
	res2, err := ag.Resume(ctx, agent.ResumeInput{
		SessionID: "two-stage",
		Token:     res1.Suspended.Token,
		Approved:  &approved,
	})
	if err != nil || res2.Suspended == nil || res2.Suspended.Kind != agent.SuspendKindTool {
		t.Fatalf("stage 2 expected tool suspend, got res=%+v err=%v", res2, err)
	}
	if res2.Suspended.Token == res1.Suspended.Token {
		t.Fatalf("expected fresh token for stage 2 suspension")
	}
	if res2.Suspended.Payload["jobId"] != "job-42" {
		t.Fatalf("missing payload jobId: %+v", res2.Suspended.Payload)
	}

	// Stage 3: webhook supplies tool output (omitting ToolCallID/Name to test auto-fill).
	res3, err := ag.Resume(ctx, agent.ResumeInput{
		SessionID:  "two-stage",
		Token:      res2.Suspended.Token,
		ToolResult: &agent.ToolResult{Content: "CI green (38/38 tests passed)"},
	})
	if err != nil {
		t.Fatalf("stage 3 resume failed: %v", err)
	}
	if res3.StopReason != "end_turn" || res3.Message.Text() != "CI build passed!" {
		t.Fatalf("unexpected stage 3 result: %+v", res3)
	}
}

func TestCancelPendingUnblocksSessionForNewRuns(t *testing.T) {
	ctx := context.Background()
	asyncTool := &funcTool{
		name:     "slow_job",
		readOnly: true,
		fn: func(_ context.Context, _ agent.ToolCall) (agent.ToolResult, error) {
			return agent.ToolResult{}, agent.Suspend("waiting external", nil)
		},
	}

	prov := &scriptProvider{
		turns: [][]agent.ModelEvent{
			{
				{Type: agent.ModelEventToolCall, ToolCall: &agent.ToolCall{ID: "j1", Name: "slow_job", Input: json.RawMessage(`{}`)}},
				{Type: agent.ModelEventDone, StopReason: "tool_use"},
			},
			{
				{Type: agent.ModelEventTextDelta, Delta: "Fresh start ok."},
				{Type: agent.ModelEventDone, StopReason: "end_turn"},
			},
		},
	}

	ag, err := agent.New(
		agent.WithProvider(prov),
		agent.WithProjectContext(nil),
		agent.WithTools(asyncTool),
	)
	if err != nil {
		t.Fatal(err)
	}

	const sid = "cancel-sess"
	res1, err := ag.Run(ctx, agent.RunInput{
		SessionID: sid,
		Blocks:    []agent.ContentBlock{agent.TextBlock("start job")},
	})
	if err != nil || res1.Suspended == nil {
		t.Fatalf("expected suspend, res=%+v err=%v", res1, err)
	}

	if err := ag.CancelPending(ctx, sid, "user closed ticket"); err != nil {
		t.Fatalf("CancelPending failed: %v", err)
	}
	if p, err := ag.PendingAction(ctx, sid); err != nil || p != nil {
		t.Fatalf("expected nil PendingAction after cancel, got p=%+v err=%v", p, err)
	}

	res2, err := ag.Run(ctx, agent.RunInput{
		SessionID: sid,
		Blocks:    []agent.ContentBlock{agent.TextBlock("new question")},
	})
	if err != nil || res2.Message.Text() != "Fresh start ok." {
		t.Fatalf("expected fresh Run to succeed after cancel, res=%+v err=%v", res2, err)
	}
}
