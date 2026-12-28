package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// dispatchTools partitions calls into contiguous read-only waves executed
// concurrently (bounded by maxToolConcurrency) separated by sequential mutating
// or state-changing barrier calls. Tools may declare static read-only status via
// ToolSpec.ReadOnly or per-call read-only status via ReadOnlyClassifier.
// If a tool or approver triggers Suspend, dispatchTools returns a non-nil
// *toolSuspendSignal capturing already-completed results and remaining unstarted
// calls so Agent.Resume can continue cleanly.
func (a *Agent) dispatchTools(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, calls []ToolCall, sq *steerQueue, usageAcc *usageAccumulator) ([]ContentBlock, *toolSuspendSignal, error) {
	results := make([]ToolResult, len(calls))
	errs := make([]error, len(calls))
	order := make([]string, len(calls))
	for i, c := range calls {
		order[i] = c.ID
	}

	limit := a.maxToolConcurrency
	if limit <= 0 {
		limit = DefaultMaxToolConcurrency
	}

	readOnly := make([]bool, len(calls))
	for i, c := range calls {
		readOnly[i] = isReadOnlyToolCall(ctx, toolMap, c)
	}

	var firstFatalErr error
	for i := 0; i < len(calls); {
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

		// Find contiguous read-only wave [i, end).
		end := i
		for end < len(calls) && readOnly[end] {
			end++
		}

		if end-i > 1 {
			sem := make(chan struct{}, limit)
			var wg sync.WaitGroup
			for idx := i; idx < end; idx++ {
				wg.Add(1)
				go func(pos int, c ToolCall) {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
						defer func() { <-sem }()
						if sq.hasInterrupt() {
							results[pos] = ToolResult{
								ToolCallID: c.ID,
								Name:       c.Name,
								Content:    "skipped: superseded by user steering message",
							}
							return
						}
						results[pos], errs[pos] = a.executeTool(ctx, sessionID, step, toolMap, c, usageAcc)
					case <-ctx.Done():
						results[pos] = ToolResult{
							ToolCallID: c.ID,
							Name:       c.Name,
							Content:    ctx.Err().Error(),
							IsError:    true,
						}
						errs[pos] = ctx.Err()
					}
				}(idx, calls[idx])
			}
			wg.Wait()

			firstSuspIdx := -1
			var firstSusp *internalSuspend
			for pos := i; pos < end; pos++ {
				if errs[pos] == nil {
					continue
				}
				var isusp *internalSuspend
				if errors.As(errs[pos], &isusp) {
					if firstSuspIdx == -1 {
						firstSuspIdx = pos
						firstSusp = isusp
					}
				} else if firstFatalErr == nil {
					firstFatalErr = errs[pos]
				}
			}
			if firstFatalErr != nil {
				for j := end; j < len(calls); j++ {
					results[j] = ToolResult{
						ToolCallID: calls[j].ID,
						Name:       calls[j].Name,
						Content:    "skipped: earlier tool call aborted",
						IsError:    true,
					}
				}
				break
			}
			if firstSuspIdx >= 0 {
				completed := make([]ToolResult, 0, i+(end-i)-1)
				completed = append(completed, results[:i]...)
				var remaining []ToolCall
				for pos := i; pos < end; pos++ {
					if pos == firstSuspIdx {
						continue
					}
					if errs[pos] == nil {
						completed = append(completed, results[pos])
					} else {
						remaining = append(remaining, calls[pos])
					}
				}
				remaining = append(remaining, calls[end:]...)
				return nil, &toolSuspendSignal{
					Kind:          firstSusp.Kind,
					Call:          calls[firstSuspIdx],
					Err:           firstSusp.Err,
					Completed:     completed,
					Remaining:     remaining,
					OriginalOrder: order,
				}, nil
			}
			i = end
			continue
		}

		// Sequential execution for a single read-only call or a mutating barrier call.
		call := calls[i]
		if err := ctx.Err(); err != nil {
			results[i] = ToolResult{
				ToolCallID: call.ID,
				Name:       call.Name,
				Content:    err.Error(),
				IsError:    true,
			}
			errs[i] = err
			if firstFatalErr == nil {
				firstFatalErr = err
			}
			i++
			continue
		}
		results[i], errs[i] = a.executeTool(ctx, sessionID, step, toolMap, call, usageAcc)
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
			// Stop running remaining tools after a fatal error (e.g. approver error),
			// synthesizing paired tool_result entries so session history stays valid.
			firstFatalErr = errs[i]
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
		i++
	}

	blocks := make([]ContentBlock, len(results))
	for i := range results {
		r := results[i]
		blocks[i] = ContentBlock{Type: BlockToolResult, ToolResult: &r}
	}
	if firstFatalErr != nil {
		return blocks, nil, firstFatalErr
	}
	return blocks, nil, nil
}

func isReadOnlyTool(ctx context.Context, t Tool, call ToolCall) bool {
	if t == nil {
		return false
	}
	if t.Spec().ReadOnly {
		return true
	}
	if cls, ok := t.(ReadOnlyClassifier); ok {
		return cls.IsReadOnlyCall(ctx, call)
	}
	return false
}

func isReadOnlyToolCall(ctx context.Context, toolMap map[string]Tool, call ToolCall) bool {
	return isReadOnlyTool(ctx, toolMap[call.Name], call)
}

func prepareToolCall(ctx context.Context, t Tool, call ToolCall) (ToolSpec, ToolCall) {
	spec := t.Spec()
	call.Destructive = call.Destructive || spec.Annotations.Destructive
	call.ReadOnly = call.ReadOnly || isReadOnlyTool(ctx, t, call)
	if ri, ok := t.(ResourceInspector); ok {
		call.Resources = ri.InspectResources(call.Input)
	}
	if len(spec.Meta) > 0 {
		merged := make(map[string]any, len(spec.Meta)+len(call.Meta))
		maps.Copy(merged, spec.Meta)
		maps.Copy(merged, call.Meta)
		call.Meta = merged
	}
	return spec, call
}

func (a *Agent) executeTool(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall, usageAcc *usageAccumulator) (ToolResult, error) {
	started := time.Now()
	t, ok := toolMap[call.Name]
	if !ok {
		a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
		return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}

	spec, call := prepareToolCall(ctx, t, call)
	a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})

	if InSubAgent(ctx) {
		if IsSubAgentTool(spec) {
			return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "nested sub-agents are not allowed", IsError: true}), nil
		}
		if IsInteractiveTool(spec) {
			return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "interactive tools are disabled inside sub-agents", IsError: true}), nil
		}
	}

	gk, ap := a.live.getPermission(), a.approver
	if runAp, ok := RunApproverFromContext(ctx); ok {
		ap = runAp
	}
	decision, err := gk.Evaluate(ctx, call, spec)
	if err != nil {
		return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "permission error: " + err.Error(), IsError: true}), nil
	}
	switch decision.Action {
	case PermissionAllow:
		return a.executeToolBody(ctx, sessionID, step, started, t, call, usageAcc)
	case PermissionDeny:
		msg := decision.Reason
		if msg == "" {
			msg = "tool call denied by policy"
		}
		return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
	case PermissionAsk, PermissionPass:
		reason := decision.Reason
		if reason == "" {
			if decision.Action == PermissionPass {
				reason = "no permission policy matched"
			} else {
				reason = "requires interactive approval"
			}
		}
		if InSubAgent(ctx) {
			return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "sub-agent runs autonomously without approval: " + reason, IsError: true}), nil
		}
		ok, aerr := ap.Approve(ctx, call, reason)
		if aerr != nil {
			if se, isSusp := AsSuspendError(aerr); isSusp {
				return ToolResult{}, &internalSuspend{Kind: SuspendKindApproval, Err: se}
			}
			if rej, isRej := AsUserRejectionError(aerr); isRej {
				return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: rej.Error(), IsError: true}), nil
			}
			return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: aerr.Error(), IsError: true}), aerr
		}
		if !ok {
			return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "tool call rejected by user", IsError: true}), nil
		}
		return a.executeToolBody(ctx, sessionID, step, started, t, call, usageAcc)
	default:
		msg := fmt.Sprintf("invalid permission action %q", decision.Action)
		return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
	}
}

func (a *Agent) executeToolApproved(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall, usageAcc *usageAccumulator) (ToolResult, error) {
	started := time.Now()
	t, ok := toolMap[call.Name]
	if !ok {
		a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
		return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}
	_, call = prepareToolCall(ctx, t, call)
	a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
	return a.executeToolBody(withApprovedCall(ctx), sessionID, step, started, t, call, usageAcc)
}

func (a *Agent) executeToolBody(ctx context.Context, sessionID string, step int, started time.Time, t Tool, call ToolCall, usageAcc *usageAccumulator) (ToolResult, error) {
	execFn := ToolExecFunc(t.Execute)
	for i := len(a.toolInterceptors) - 1; i >= 0; i-- {
		execFn = a.toolInterceptors[i](execFn)
	}

	toolCtx := withParentToolHooks(ctx, &parentToolHooks{
		sessionID:  sessionID,
		step:       step,
		toolCallID: call.ID,
		toolName:   call.Name,
		emit: func(ev Event) {
			a.emit(ctx, ev)
		},
		usage: usageAcc,
	})
	var cancel context.CancelFunc
	if a.toolTimeout > 0 {
		toolCtx, cancel = context.WithTimeout(toolCtx, a.toolTimeout)
		defer cancel()
	}

	res, err := invokeToolSafely(toolCtx, execFn, call)
	if err != nil {
		if se, isSusp := AsSuspendError(err); isSusp {
			if InSubAgent(ctx) {
				msg := strings.TrimSpace(se.Reason)
				if msg == "" {
					msg = "tool attempted interactive suspension"
				}
				res = ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "sub-agent cannot suspend for interactive input: " + msg, IsError: true}
			} else {
				return ToolResult{}, &internalSuspend{Kind: SuspendKindTool, Err: se}
			}
		} else {
			res = ToolResult{ToolCallID: call.ID, Name: call.Name, Content: err.Error(), IsError: true}
		}
	}
	if res.ToolCallID == "" {
		res.ToolCallID = call.ID
	}
	if res.Name == "" {
		res.Name = call.Name
	}
	if a.truncator != nil {
		if res.Content != "" {
			res.Content = a.truncator.Truncate(call.Name, res.Content)
		}
		for i := range res.Blocks {
			if res.Blocks[i].Type == BlockText && res.Blocks[i].Text != "" {
				res.Blocks[i].Text = a.truncator.Truncate(call.Name, res.Blocks[i].Text)
			}
		}
	}
	return a.finishTool(ctx, sessionID, step, started, res), nil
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
			cut := 200
			for cut > 0 && !utf8.RuneStart(errMsg[cut]) {
				cut--
			}
			errMsg = errMsg[:cut]
		}
		parts = append(parts, b.ToolResult.Name+"|"+input+"|"+errMsg)
	}
	return true, strings.Join(parts, "\n")
}

func (a *Agent) finishTool(ctx context.Context, sessionID string, step int, started time.Time, res ToolResult) ToolResult {
	a.emit(ctx, Event{
		Type:       EventToolEnd,
		SessionID:  sessionID,
		Step:       step,
		ToolResult: &res,
		DurationMs: time.Since(started).Milliseconds(),
	})
	return res
}
