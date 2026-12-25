package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

// dispatchTools runs all-read-only batches concurrently (bounded by maxToolConcurrency)
// while keeping mutating batches sequential. If a tool or approver triggers Suspend,
// dispatchTools returns a non-nil *toolSuspendSignal capturing already-completed results
// and remaining unstarted calls so Agent.Resume can continue cleanly.
func (e *Agent) dispatchTools(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, calls []ToolCall, sq *steerQueue) ([]ContentBlock, *toolSuspendSignal, error) {
	results := make([]ToolResult, len(calls))
	errs := make([]error, len(calls))
	order := make([]string, len(calls))
	for i, c := range calls {
		order[i] = c.ID
	}

	allReadOnly := len(calls) > 1
	if allReadOnly {
		for _, c := range calls {
			t, ok := toolMap[c.Name]
			if !ok || !t.Spec().ReadOnly {
				allReadOnly = false
				break
			}
		}
	}

	if allReadOnly {
		limit := e.maxToolConcurrency
		if limit <= 0 {
			limit = DefaultMaxToolConcurrency
		}
		sem := make(chan struct{}, limit)
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func(idx int, c ToolCall) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
					if sq.hasInterrupt() {
						results[idx] = ToolResult{
							ToolCallID: c.ID,
							Name:       c.Name,
							Content:    "skipped: superseded by user steering message",
						}
						return
					}
					results[idx], errs[idx] = e.executeTool(ctx, sessionID, step, toolMap, c)
				case <-ctx.Done():
					results[idx] = ToolResult{
						ToolCallID: c.ID,
						Name:       c.Name,
						Content:    ctx.Err().Error(),
						IsError:    true,
					}
					errs[idx] = ctx.Err()
				}
			}(i, call)
		}
		wg.Wait()

		// Check if any concurrent read-only tool suspended.
		firstSuspIdx := -1
		var firstSusp *internalSuspend
		for i, err := range errs {
			if err == nil {
				continue
			}
			var isusp *internalSuspend
			if errors.As(err, &isusp) {
				if firstSuspIdx == -1 {
					firstSuspIdx = i
					firstSusp = isusp
				}
			} else {
				// Non-suspend fatal error takes precedence.
				blocks := make([]ContentBlock, len(results))
				for k := range results {
					r := results[k]
					blocks[k] = ContentBlock{Type: BlockToolResult, ToolResult: &r}
				}
				return blocks, nil, err
			}
		}
		if firstSuspIdx >= 0 {
			var completed []ToolResult
			var remaining []ToolCall
			for i := range calls {
				if i == firstSuspIdx {
					continue
				}
				if errs[i] == nil {
					completed = append(completed, results[i])
				} else {
					remaining = append(remaining, calls[i])
				}
			}
			return nil, &toolSuspendSignal{
				Kind:          firstSusp.Kind,
				Call:          calls[firstSuspIdx],
				Err:           firstSusp.Err,
				Completed:     completed,
				Remaining:     remaining,
				OriginalOrder: order,
			}, nil
		}
	} else {
		for i, call := range calls {
			if sq.hasInterrupt() {
				for j := i; j < len(calls); j++ {
					results[j] = ToolResult{
						ToolCallID: calls[j].ID,
						Name:       calls[j].Name,
						Content:    "skipped: superseded by user steering message",
					}
				}
				break
			}
			if err := ctx.Err(); err != nil {
				results[i] = ToolResult{
					ToolCallID: call.ID,
					Name:       call.Name,
					Content:    err.Error(),
					IsError:    true,
				}
				errs[i] = err
				continue
			}
			results[i], errs[i] = e.executeTool(ctx, sessionID, step, toolMap, call)
			if errs[i] != nil {
				var isusp *internalSuspend
				if errors.As(errs[i], &isusp) {
					completed := append([]ToolResult(nil), results[:i]...)
					remaining := append([]ToolCall(nil), calls[i+1:]...)
					return nil, &toolSuspendSignal{
						Kind:          isusp.Kind,
						Call:          call,
						Err:           isusp.Err,
						Completed:     completed,
						Remaining:     remaining,
						OriginalOrder: order,
					}, nil
				}
				// Stop running remaining mutating tools after a fatal error (e.g. approver rejection error),
				// but synthesize paired tool_result entries so session history remains valid.
				for j := i + 1; j < len(calls); j++ {
					results[j] = ToolResult{
						ToolCallID: calls[j].ID,
						Name:       calls[j].Name,
						Content:    "skipped: earlier tool call aborted",
						IsError:    true,
					}
				}
				break
			}
		}
	}

	blocks := make([]ContentBlock, len(results))
	for i := range results {
		r := results[i]
		blocks[i] = ContentBlock{Type: BlockToolResult, ToolResult: &r}
	}
	for _, err := range errs {
		if err != nil {
			return blocks, nil, err
		}
	}
	return blocks, nil, nil
}

func (e *Agent) executeTool(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall) (ToolResult, error) {
	started := time.Now()
	t, ok := toolMap[call.Name]
	if !ok {
		e.emit(Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}

	spec := t.Spec()
	if len(spec.Meta) > 0 || spec.ReadOnly {
		merged := make(map[string]any, len(spec.Meta)+len(call.Meta)+1)
		maps.Copy(merged, spec.Meta)
		if spec.ReadOnly {
			merged["readOnly"] = true
		}
		maps.Copy(merged, call.Meta)
		call.Meta = merged
	}
	e.emit(Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})

	e.mu.RLock()
	gk, ap := e.permission, e.approver
	e.mu.RUnlock()
	decision, err := gk.Evaluate(ctx, call, spec)
	if err != nil {
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "permission error: " + err.Error(), IsError: true}), nil
	}
	switch decision.Action {
	case PermissionDeny:
		msg := decision.Reason
		if msg == "" {
			msg = "tool call denied by policy"
		}
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
	case PermissionAsk:
		ok, aerr := ap.Approve(ctx, call, decision.Reason)
		if aerr != nil {
			if se, isSusp := AsSuspendError(aerr); isSusp {
				return ToolResult{}, &internalSuspend{Kind: SuspendKindApproval, Err: se}
			}
			if rej, isRej := AsUserRejectionError(aerr); isRej {
				return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: rej.Error(), IsError: true}), nil
			}
			return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: aerr.Error(), IsError: true}), aerr
		}
		if !ok {
			return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "tool call rejected by user", IsError: true}), nil
		}
	}

	return e.executeToolBody(ctx, sessionID, step, started, t, call)
}

func (e *Agent) executeToolApproved(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall) (ToolResult, error) {
	started := time.Now()
	e.emit(Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})

	t, ok := toolMap[call.Name]
	if !ok {
		return e.finishTool(sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}
	return e.executeToolBody(ctx, sessionID, step, started, t, call)
}

func (e *Agent) executeToolBody(ctx context.Context, sessionID string, step int, started time.Time, t Tool, call ToolCall) (ToolResult, error) {
	execFn := ToolExecFunc(t.Execute)
	for i := len(e.toolInterceptors) - 1; i >= 0; i-- {
		execFn = e.toolInterceptors[i](execFn)
	}

	toolCtx := ctx
	var cancel context.CancelFunc
	if e.toolTimeout > 0 {
		toolCtx, cancel = context.WithTimeout(ctx, e.toolTimeout)
		defer cancel()
	}

	res, err := invokeToolSafely(toolCtx, execFn, call)
	if err != nil {
		if se, isSusp := AsSuspendError(err); isSusp {
			return ToolResult{}, &internalSuspend{Kind: SuspendKindTool, Err: se}
		}
		res = ToolResult{ToolCallID: call.ID, Name: call.Name, Content: err.Error(), IsError: true}
	}
	if res.ToolCallID == "" {
		res.ToolCallID = call.ID
	}
	if res.Name == "" {
		res.Name = call.Name
	}
	if e.truncator != nil {
		if res.Content != "" {
			res.Content = e.truncator.Truncate(call.Name, res.Content)
		}
		for i := range res.Blocks {
			if res.Blocks[i].Type == BlockText && res.Blocks[i].Text != "" {
				res.Blocks[i].Text = e.truncator.Truncate(call.Name, res.Blocks[i].Text)
			}
		}
	}
	return e.finishTool(sessionID, step, started, res), nil
}

func invokeToolSafely(ctx context.Context, fn ToolExecFunc, call ToolCall) (res ToolResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool %s panicked: %v", call.Name, r)
		}
	}()
	return fn(ctx, call)
}

func toolBatchErrorSignature(calls []ToolCall, blocks []ContentBlock) (bool, string) {
	if len(blocks) == 0 {
		return false, ""
	}
	var parts []string
	for i, b := range blocks {
		if b.ToolResult == nil || !b.ToolResult.IsError {
			return false, ""
		}
		var input string
		if i < len(calls) {
			input = strings.TrimSpace(string(calls[i].Input))
		}
		errMsg := b.ToolResult.TextContent()
		if len(errMsg) > 200 {
			errMsg = errMsg[:200]
		}
		parts = append(parts, b.ToolResult.Name+"|"+input+"|"+errMsg)
	}
	return true, strings.Join(parts, "\n")
}

func (e *Agent) finishTool(sessionID string, step int, started time.Time, res ToolResult) ToolResult {
	e.emit(Event{
		Type:       EventToolEnd,
		SessionID:  sessionID,
		Step:       step,
		ToolResult: &res,
		DurationMs: time.Since(started).Milliseconds(),
	})
	return res
}
