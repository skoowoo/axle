package axle

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

func TestSessionHandleLifecycleAndOperations(t *testing.T) {
	ctx := context.Background()

	// 1. Nil & uninitialized safety.
	var nilSess *Session
	if nilSess.ID() != "" || nilSess.IsRunning() || nilSess.Steer(TextBlock("x")) || nilSess.FollowUp(TextBlock("x")) {
		t.Fatal("nil session should return empty/false safely")
	}
	if _, err := nilSess.RunText(ctx, "hi"); err == nil {
		t.Fatal("expected error from nil session RunText")
	}
	if _, err := (*Harness)(nil).Session("x").History(ctx); err == nil {
		t.Fatal("expected error from nil harness session History")
	}

	// 2. Run, History, Compact, Fork, and auto-UUID.
	toolEntered := make(chan struct{}, 1)
	toolRelease := make(chan struct{})
	var callNum atomic.Int32

	prov := &scriptedProvider{next: func(_ int, req runtime.ModelRequest) []runtime.ModelEvent {
		n := callNum.Add(1)
		switch n {
		case 1:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "reply-1"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 2:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "reply-2"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 3:
			// Forked session turn.
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "fork-reply"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 4:
			// Active run for IsRunning + Steer + FollowUp.
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "blk1", Name: "wait_tool", Input: json.RawMessage(`{}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		case 5:
			// After steer injection, finish turn.
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "steered-done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 6:
			// FollowUp turn automatically executes.
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "followup-done"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		case 7:
			// Suspend/Resume test: trigger approval suspension.
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "susp1", Name: "gated_tool", Input: json.RawMessage(`{}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		case 8:
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventTextDelta, Delta: "resumed-ok"},
				{Type: runtime.ModelEventDone, StopReason: "end_turn"},
			}
		default:
			// Second suspend for CancelPending test.
			return []runtime.ModelEvent{
				{Type: runtime.ModelEventToolCall, ToolCall: &runtime.ToolCall{
					ID: "susp2", Name: "gated_tool", Input: json.RawMessage(`{}`),
				}},
				{Type: runtime.ModelEventDone, StopReason: "tool_use"},
			}
		}
	}}

	var gatedCalls atomic.Int32
	h, err := Open(ctx, Config{
		Model:     ModelConfig{LLMProvider: prov, Model: "mock/test"},
		Workspace: WorkspaceConfig{DisableWorkspace: true},
		Tools: ToolsConfig{
			Static: []runtime.Tool{
				NewFuncTool("wait_tool", "Blocks until released", func(_ context.Context, _ struct{}) (string, error) {
					select {
					case toolEntered <- struct{}{}:
					default:
					}
					<-toolRelease
					return "released", nil
				}),
				NewFuncTool("gated_tool", "Requires approval", func(_ context.Context, _ struct{}) (string, error) {
					gatedCalls.Add(1)
					return "gated-ok", nil
				}),
			},
		},
		Permission: PermissionConfig{
			Rules: &permission.Rules{Mode: ModeStandard},
			Checkers: []runtime.PermissionChecker{
				runtime.PermissionCheckerFunc(func(_ context.Context, call runtime.ToolCall, _ runtime.ToolSpec) (runtime.PermissionDecision, error) {
					if call.Name == "gated_tool" {
						return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "need approval"}, nil
					}
					return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
				}),
			},
		},
		Session: SessionConfig{
			Compactor: runtime.CompactorFunc(func(_ context.Context, _ runtime.CompactState) (runtime.CompactOutput, error) {
				return runtime.CompactOutput{Summary: "## Compacted\nSummary text"}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// Empty ID auto-generates a UUID.
	auto := h.Session("   ")
	if auto.ID() == "" {
		t.Fatal("expected auto-generated session ID")
	}

	s := h.Session("chat-1")
	if s.ID() != "chat-1" {
		t.Fatalf("ID() = %q, want chat-1", s.ID())
	}
	if s.IsRunning() || s.Steer(TextBlock("idle")) || s.FollowUp(TextBlock("idle")) {
		t.Fatal("expected idle session control methods to return false")
	}

	r1, err := s.RunText(ctx, "hello")
	if err != nil || r1.SessionID != "chat-1" || r1.Message.Text() != "reply-1" {
		t.Fatalf("RunText: res=%+v err=%v", r1, err)
	}
	// Run always targets s.ID() even if caller passes another SessionID in RunInput.
	r2, err := s.Run(ctx, RunInput{SessionID: "wrong-id", Blocks: []ContentBlock{TextBlock("second")}})
	if err != nil || r2.SessionID != "chat-1" || r2.Message.Text() != "reply-2" {
		t.Fatalf("Run: res=%+v err=%v", r2, err)
	}

	recs, err := s.History(ctx)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	var msgCount int
	for _, r := range recs {
		if r.Kind == runtime.RecordMessage {
			msgCount++
		}
	}
	if msgCount < 4 {
		t.Fatalf("expected >=4 message records, got %d", msgCount)
	}

	summary, err := s.Compact(ctx, "")
	if err != nil || !strings.Contains(summary, "Summary text") {
		t.Fatalf("Compact: summary=%q err=%v", summary, err)
	}

	forked, err := s.Fork(ctx, "", "chat-1-fork")
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if forked.ID() != "chat-1-fork" {
		t.Fatalf("forked ID = %q, want chat-1-fork", forked.ID())
	}
	rFork, err := forked.RunText(ctx, "continue on fork")
	if err != nil || rFork.SessionID != "chat-1-fork" || rFork.Message.Text() != "fork-reply" {
		t.Fatalf("fork RunText: res=%+v err=%v", rFork, err)
	}

	// 3. Live IsRunning + Steer + FollowUp on a running session.
	live := h.Session("live-1")
	runDone := make(chan struct {
		res *RunResult
		err error
	}, 1)
	go func() {
		res, rerr := live.RunText(ctx, "start blocking")
		runDone <- struct {
			res *RunResult
			err error
		}{res, rerr}
	}()
	<-toolEntered
	if !live.IsRunning() {
		t.Fatal("expected live.IsRunning() == true while tool is active")
	}
	if !live.Steer(TextBlock("adjust course")) {
		t.Fatal("expected live.Steer() == true during active run")
	}
	if !live.FollowUp(TextBlock("follow up now")) {
		t.Fatal("expected live.FollowUp() == true during active run")
	}
	close(toolRelease)
	gotLive := <-runDone
	if gotLive.err != nil || gotLive.res.Message.Text() != "followup-done" {
		t.Fatalf("live run failed: res=%+v err=%v", gotLive.res, gotLive.err)
	}

	// 4. Pending + Resume + CancelPending on a suspended session.
	susp := h.Session("susp-1")
	resSusp, err := susp.Run(ctx, RunInput{
		Blocks:   []ContentBlock{TextBlock("run gated")},
		Approver: runtime.SuspendApprover(),
	})
	if err != nil || resSusp.StopReason != runtime.StopSuspended || resSusp.PendingAction == nil {
		t.Fatalf("expected suspend, got res=%+v err=%v", resSusp, err)
	}
	pending, err := susp.Pending(ctx)
	if err != nil || pending == nil || pending.Token != resSusp.PendingAction.Token {
		t.Fatalf("Pending: %+v err=%v", pending, err)
	}
	approved := true
	resResumed, err := susp.Resume(ctx, ResumeInput{
		Token:    pending.Token,
		Approved: &approved,
	})
	if err != nil || resResumed.Message.Text() != "resumed-ok" || gatedCalls.Load() != 1 {
		t.Fatalf("Resume: res=%+v err=%v gatedCalls=%d", resResumed, err, gatedCalls.Load())
	}

	// Trigger a second suspension and cancel it via CancelPending.
	resSusp2, err := susp.Run(ctx, RunInput{
		Blocks:   []ContentBlock{TextBlock("run gated again")},
		Approver: runtime.SuspendApprover(),
	})
	if err != nil || resSusp2.StopReason != runtime.StopSuspended {
		t.Fatalf("expected second suspend, got res=%+v err=%v", resSusp2, err)
	}
	if err := susp.CancelPending(ctx, "user aborted"); err != nil {
		t.Fatalf("CancelPending: %v", err)
	}
	afterCancel, err := susp.Pending(ctx)
	if err != nil || afterCancel != nil {
		t.Fatalf("expected no pending action after CancelPending, got %+v err=%v", afterCancel, err)
	}
}
