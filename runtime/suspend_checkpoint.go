package runtime

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"
)

// --- Checkpoint Lookup ---

// activeCheckpoint scans the append-only session records and returns the latest
// unresolved SuspendCheckpoint, or nil if no suspension is active.
func activeCheckpoint(records []Record) *SuspendCheckpoint {
	resolved := map[string]bool{}
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		switch r.Kind {
		case RecordResume:
			if r.ResumeToken != "" {
				resolved[r.ResumeToken] = true
			}
		case RecordSuspend:
			if r.Suspend != nil && r.Suspend.Action.Token != "" {
				if resolved[r.Suspend.Action.Token] {
					return nil
				}
				cp := *r.Suspend
				return &cp
			}
		}
	}
	return nil
}

// loadCheckpoint loads sessionID's active log together with its unresolved
// SuspendCheckpoint (nil when the session is not suspended).
func loadCheckpoint(ctx context.Context, store SessionStore, sessionID string) ([]Record, *SuspendCheckpoint, error) {
	records, err := store.Load(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	return records, activeCheckpoint(records), nil
}

// --- Checkpoint Entity ---

// validateResume checks that in carries the token and payload required by cp
// before any session state is mutated.
func (cp *SuspendCheckpoint) validateResume(in ResumeInput) error {
	if in.Token == "" || in.Token != cp.Action.Token {
		return ErrInvalidResumeToken
	}
	switch cp.Action.Kind {
	case SuspendKindTool:
		if in.ToolResult == nil {
			return errors.New("agent: ResumeSuspended requires ToolResult for tool suspension")
		}
	case SuspendKindApproval:
		if in.Approved == nil && in.ToolResult == nil {
			return errors.New("agent: ResumeSuspended requires Approved (or ToolResult) for approval suspension")
		}
	}
	return nil
}

// progress restores the loop counters captured when cp was persisted.
func (cp *SuspendCheckpoint) progress() LoopProgress {
	return LoopProgress{
		Steps:                 cp.Step,
		TotalUsage:            cp.TotalUsage,
		ConsecutiveToolErrors: cp.ConsecutiveToolErrors,
		RepeatFailCount:       cp.RepeatFailCount,
		LastFailSig:           cp.LastFailSig,
	}
}

// cancelledResultBlocks returns tool results for the whole suspended batch in its
// original order, marking the pending and remaining calls as cancelled.
func (cp *SuspendCheckpoint) cancelledResultBlocks(reason string) []ContentBlock {
	completed := make(map[string]ToolResult, len(cp.CompletedResults)+1+len(cp.RemainingCalls))
	for _, r := range cp.CompletedResults {
		completed[r.ToolCallID] = r
	}
	cancel := func(c ToolCall) {
		completed[c.ID] = ToolResult{
			ToolCallID: c.ID,
			Name:       c.Name,
			Content:    "cancelled: " + reason,
			IsError:    true,
		}
	}
	cancel(cp.Action.ToolCall)
	for _, rem := range cp.RemainingCalls {
		cancel(rem)
	}
	return orderToolResultBlocks(completed, cp.OriginalOrder)
}

// resumeLoopConfig rebuilds the loop configuration for resuming cp, layering
// ResumeInput overrides on top of the persisted checkpoint and Agent defaults.
func (a *Agent) resumeLoopConfig(cp *SuspendCheckpoint, in ResumeInput, records []Record, started time.Time) loopConfig {
	model := a.resolveModel(cp.Model)
	if in.Model != "" && in.Model != "default" {
		model = in.Model
	}
	baseReasoning := cp.Reasoning
	if baseReasoning == "" {
		baseReasoning = a.reasoning
	}
	runReminder := strings.TrimSpace(cp.Reminder)
	if extra := strings.TrimSpace(in.Reminder); extra != "" {
		if runReminder != "" {
			runReminder += "\n\n" + extra
		} else {
			runReminder = extra
		}
	}
	respFmt := cp.ResponseFormat
	if in.ResponseFormat != nil {
		respFmt = in.ResponseFormat
	}
	meta := cloneMeta(cp.Meta)
	maps.Copy(meta, in.Meta)

	if cp.ElapsedMs > 0 {
		started = started.Add(-time.Duration(cp.ElapsedMs) * time.Millisecond)
	}
	step := cp.Step
	if step <= 0 {
		step = 1
	}
	return loopConfig{
		started:        started,
		store:          a.sessions,
		sessionID:      in.SessionID,
		model:          model,
		reasoning:      a.resolveReasoning(baseReasoning, in.Reasoning),
		runReminder:    runReminder,
		responseFormat: respFmt,
		meta:           meta,
		records:        records,
		userRecID:      cp.KeepFrom,
		currentInput:   latestUserInputBlocks(records),
		resume:         &resumeSpec{cp: cp, input: in, step: step},
	}
}

// --- Pure Helpers ---

// orderToolResultBlocks arranges completed tool results in OriginalOrder,
// appending any additional entries not listed in order.
func orderToolResultBlocks(completed map[string]ToolResult, order []string) []ContentBlock {
	seen := make(map[string]bool, len(completed))
	out := make([]ContentBlock, 0, len(completed))
	for _, id := range order {
		if r, ok := completed[id]; ok {
			rc := r
			out = append(out, ContentBlock{Type: BlockToolResult, ToolResult: &rc})
			seen[id] = true
		}
	}
	for id, r := range completed {
		if !seen[id] {
			rc := r
			out = append(out, ContentBlock{Type: BlockToolResult, ToolResult: &rc})
		}
	}
	return out
}

func toolCallsByMessageID(records []Record, id string) []ToolCall {
	if id != "" {
		for i := len(records) - 1; i >= 0; i-- {
			if records[i].Message != nil && records[i].Message.ID == id {
				return records[i].Message.ToolCalls()
			}
		}
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Message != nil && records[i].Message.Role == RoleAssistant {
			if calls := records[i].Message.ToolCalls(); len(calls) > 0 {
				return calls
			}
		}
	}
	return nil
}
