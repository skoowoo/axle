package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
)

func TestDefaultPermissionMode(t *testing.T) {
	if got := defaultPermissionMode(true, ""); got != permission.ModeReadOnly {
		t.Fatalf("headless default = %s, want readonly", got)
	}
	if got := defaultPermissionMode(false, ""); got != permission.ModeSafe {
		t.Fatalf("interactive default = %s, want safe", got)
	}
	if got := defaultPermissionMode(true, "bypass"); got != permission.ModeBypass {
		t.Fatalf("explicit mode = %s, want bypass", got)
	}
}

func TestHeadlessSafeApproverFailsClosed(t *testing.T) {
	ok, err := headlessSafeApprover().Approve(context.Background(), agent.ToolCall{Name: "write"}, "ask")
	if ok || err == nil || !strings.Contains(err.Error(), "--permission-mode bypass") {
		t.Fatalf("expected fail-closed approval, ok=%v err=%v", ok, err)
	}
}

func TestHeadlessRunError(t *testing.T) {
	if err := headlessRunError(&agent.RunResult{StopReason: "end_turn"}); err != nil {
		t.Fatalf("successful run should not error: %v", err)
	}
	if err := headlessRunError(&agent.RunResult{StopReason: "max_steps"}); err == nil {
		t.Fatal("expected max_steps to fail the process")
	}
}

func TestHeadlessJSONSinkCoalescesDeltas(t *testing.T) {
	var buf bytes.Buffer
	sink := newHeadlessJSONSink(&buf, true)
	sink.Emit(agent.Event{Type: agent.EventRunStart, SessionID: "sess-1", Status: "working"})
	sink.Emit(agent.Event{Type: agent.EventThoughtDelta, SessionID: "sess-1", Step: 1, Delta: "The"})
	sink.Emit(agent.Event{Type: agent.EventThoughtDelta, SessionID: "sess-1", Step: 1, Delta: " user"})
	sink.Emit(agent.Event{Type: agent.EventTextDelta, SessionID: "sess-1", Step: 1, Delta: "AX"})
	sink.Emit(agent.Event{Type: agent.EventTextDelta, SessionID: "sess-1", Step: 1, Delta: "LE"})
	sink.Emit(agent.Event{Type: agent.EventRunEnd, SessionID: "sess-1", Step: 1, StopReason: "end_turn"})
	sink.Flush()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 coalesced events, got %d:\n%s", len(lines), buf.String())
	}
	var thought, text, start agent.Event
	if err := json.Unmarshal([]byte(lines[0]), &start); err != nil {
		t.Fatal(err)
	}
	if start.SessionID != "" {
		t.Fatalf("expected omitted sessionId, got %q", start.SessionID)
	}
	if err := json.Unmarshal([]byte(lines[1]), &thought); err != nil {
		t.Fatal(err)
	}
	if thought.Type != agent.EventThoughtDelta || thought.Delta != "The user" {
		t.Fatalf("unexpected thought event: %+v", thought)
	}
	if err := json.Unmarshal([]byte(lines[2]), &text); err != nil {
		t.Fatal(err)
	}
	if text.Type != agent.EventTextDelta || text.Delta != "AXLE" {
		t.Fatalf("unexpected text event: %+v", text)
	}
}
