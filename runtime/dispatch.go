package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// dispatchTools partitions calls into contiguous parallel-safe waves executed
// concurrently (bounded by maxToolConcurrency) separated by exclusive serial
// barrier calls. Scheduling is derived from ToolAnnotations.Concurrency (defaulting
// to Exclusive for Interactive tools, Parallel for static/dynamic ReadOnly tools,
// and Exclusive for mutating tools).
//
// Each parallel wave runs in two phases:
//  1. Sequential admission: prepareToolCall, permission evaluation, and any
//     interactive/async approval run in call order so approval UIs never race
//     and Suspend checkpoints capture exact boundaries.
//  2. Concurrent execution: admitted calls execute in parallel bounded by
//     maxToolConcurrency.
//
// If a tool or approver triggers Suspend, dispatchTools returns a non-nil
// *toolSuspendSignal capturing already-completed results and remaining unstarted
// calls so Agent.Resume can continue cleanly.
func (a *Agent) dispatchTools(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, calls []ToolCall, sq *steerQueue, usageAcc *usageAccumulator) (toolBatchOutcome, *toolSuspendSignal, error) {
	results := make([]ToolResult, len(calls))
	errs := make([]error, len(calls))
	order := make([]string, len(calls))
	for i, c := range calls {
		order[i] = c.ID
	}

	limit := a.budgets.maxToolConcurrency
	if limit <= 0 {
		limit = DefaultMaxToolConcurrency
	}

	parallel := make([]bool, len(calls))
	for i, c := range calls {
		parallel[i] = isParallelTool(ctx, toolMap[c.Name], c)
	}

	maxParallel := 0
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

		// Find contiguous parallel-safe wave [i, end).
		end := i
		for end < len(calls) && parallel[end] {
			end++
		}

		if end-i > 1 {
			type admittedItem struct {
				pos          int
				tool         Tool
				spec         ToolSpec
				call         ToolCall
				started      time.Time
				startEmitted bool
			}
			var admitted []admittedItem
			resolvedInAdmission := make([]bool, end-i)

			// Phase 1: Sequential admission (policy evaluation & approval in order).
			for pos := i; pos < end; pos++ {
				if sq.hasInterrupt() {
					for j := pos; j < len(calls); j++ {
						results[j] = ToolResult{
							ToolCallID: calls[j].ID,
							Name:       calls[j].Name,
							Content:    "skipped: superseded by user steering message",
						}
					}
					// Skip remaining waves after this one as well.
					end = len(calls)
					break
				}
				if err := ctx.Err(); err != nil {
					results[pos] = ToolResult{
						ToolCallID: calls[pos].ID,
						Name:       calls[pos].Name,
						Content:    err.Error(),
						IsError:    true,
					}
					errs[pos] = err
					resolvedInAdmission[pos-i] = true
					if firstFatalErr == nil {
						firstFatalErr = err
					}
					for j := pos + 1; j < len(calls); j++ {
						results[j] = ToolResult{
							ToolCallID: calls[j].ID,
							Name:       calls[j].Name,
							Content:    "skipped: earlier tool call aborted",
							IsError:    true,
						}
					}
					break
				}

				adm, immRes, immErr := a.admitTool(ctx, sessionID, step, toolMap, calls[pos], true)
				if immErr != nil {
					var isusp *internalSuspend
					if errors.As(immErr, &isusp) {
						completed := make([]ToolResult, 0, i+(pos-i))
						completed = append(completed, results[:i]...)
						for prev := i; prev < pos; prev++ {
							if resolvedInAdmission[prev-i] {
								completed = append(completed, results[prev])
							}
						}
						var remaining []ToolCall
						for _, item := range admitted {
							remaining = append(remaining, calls[item.pos])
						}
						remaining = append(remaining, calls[pos+1:]...)
						return toolBatchOutcome{}, &toolSuspendSignal{
							Kind:          isusp.Kind,
							Call:          calls[pos],
							Err:           isusp.Err,
							Completed:     completed,
							Remaining:     remaining,
							OriginalOrder: order,
							ParallelUsed:  maxParallel,
						}, nil
					}
					results[pos] = immRes
					errs[pos] = immErr
					resolvedInAdmission[pos-i] = true
					firstFatalErr = immErr
					for j := pos + 1; j < len(calls); j++ {
						results[j] = ToolResult{
							ToolCallID: calls[j].ID,
							Name:       calls[j].Name,
							Content:    "skipped: earlier tool call aborted",
							IsError:    true,
						}
					}
					break
				}
				if adm == nil {
					results[pos] = immRes
					resolvedInAdmission[pos-i] = true
					continue
				}
				admitted = append(admitted, admittedItem{
					pos:          pos,
					tool:         adm.tool,
					spec:         adm.spec,
					call:         adm.call,
					started:      adm.started,
					startEmitted: adm.startEmitted,
				})
			}

			if firstFatalErr != nil {
				// Any previously admitted calls in this wave were not started.
				for _, item := range admitted {
					results[item.pos] = ToolResult{
						ToolCallID: item.call.ID,
						Name:       item.call.Name,
						Content:    "skipped: earlier tool call aborted",
						IsError:    true,
					}
				}
				break
			}

			// Phase 2: Concurrent execution of admitted calls bounded by maxToolConcurrency.
			if len(admitted) > 0 {
				sem := make(chan struct{}, limit)
				var started atomic.Int32
				var wg sync.WaitGroup
				for _, item := range admitted {
					wg.Add(1)
					go func(it admittedItem) {
						defer wg.Done()
						select {
						case sem <- struct{}{}:
							defer func() { <-sem }()
							if sq.hasInterrupt() {
								res := ToolResult{
									ToolCallID: it.call.ID,
									Name:       it.call.Name,
									Content:    "skipped: superseded by user steering message",
								}
								if it.startEmitted {
									results[it.pos] = a.finishTool(ctx, sessionID, step, time.Now(), res)
								} else {
									results[it.pos] = res
								}
								return
							}
							started.Add(1)
							it.started = time.Now()
							if !it.startEmitted {
								a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &it.call})
							}
							results[it.pos], errs[it.pos] = a.executeToolBody(ctx, sessionID, step, it.started, it.tool, it.spec, it.call, usageAcc)
						case <-ctx.Done():
							res := ToolResult{
								ToolCallID: it.call.ID,
								Name:       it.call.Name,
								Content:    ctx.Err().Error(),
								IsError:    true,
							}
							if it.startEmitted {
								results[it.pos] = a.finishTool(ctx, sessionID, step, time.Now(), res)
							} else {
								results[it.pos] = res
							}
							errs[it.pos] = ctx.Err()
						}
					}(item)
				}
				wg.Wait()
				if width := min(int(started.Load()), limit); width > maxParallel {
					maxParallel = width
				}
			}

			firstSuspIdx := -1
			var firstSusp *internalSuspend
			for pos := i; pos < end && pos < len(calls); pos++ {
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
				return toolBatchOutcome{}, &toolSuspendSignal{
					Kind:          firstSusp.Kind,
					Call:          calls[firstSuspIdx],
					Err:           firstSusp.Err,
					Completed:     completed,
					Remaining:     remaining,
					OriginalOrder: order,
					ParallelUsed:  maxParallel,
				}, nil
			}
			i = end
			continue
		}

		// Sequential execution for a single parallel-safe call or an exclusive barrier call.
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
		var executed bool
		results[i], errs[i], executed = a.executeTool(ctx, sessionID, step, toolMap, call, usageAcc)
		if executed && maxParallel < 1 {
			maxParallel = 1
		}
		if errs[i] != nil {
			var isusp *internalSuspend
			if errors.As(errs[i], &isusp) {
				completed := append([]ToolResult(nil), results[:i]...)
				remaining := append([]ToolCall(nil), calls[i+1:]...)
				return toolBatchOutcome{}, &toolSuspendSignal{
					Kind:          isusp.Kind,
					Call:          call,
					Err:           isusp.Err,
					Completed:     completed,
					Remaining:     remaining,
					OriginalOrder: order,
					ParallelUsed:  maxParallel,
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
	outcome := buildToolBatchOutcome(calls, blocks, maxParallel)
	if firstFatalErr != nil {
		return outcome, nil, firstFatalErr
	}
	return outcome, nil, nil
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

func isParallelTool(ctx context.Context, t Tool, call ToolCall) bool {
	if t == nil {
		return false
	}
	spec := t.Spec()
	if spec.Annotations.Interactive {
		// Interactive tools block for human input and must never race concurrently.
		return false
	}
	switch spec.Annotations.Concurrency {
	case ToolConcurrencyDefault:
		return isReadOnlyTool(ctx, t, call)
	case ToolConcurrencyParallel:
		return true
	case ToolConcurrencyExclusive:
		return false
	default:
		// Fail closed on unknown concurrency values.
		return false
	}
}

func prepareToolCall(ctx context.Context, t Tool, call ToolCall) (ToolSpec, ToolCall) {
	spec := t.Spec()
	call.Destructive = call.Destructive || spec.Annotations.Destructive
	call.ReadOnly = call.ReadOnly || isReadOnlyTool(ctx, t, call)
	if call.Title == "" {
		call.Title = spec.Annotations.Title
	}
	if call.RemoteName == "" {
		call.RemoteName = spec.Annotations.RemoteName
	}
	if call.Server == "" {
		call.Server = spec.Annotations.Server
	}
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

type admittedTool struct {
	tool         Tool
	spec         ToolSpec
	call         ToolCall
	started      time.Time
	startEmitted bool
}

// admitTool runs tool lookup, sub-agent structural checks, permission evaluation,
// and (when required) approval. When deferStartForAllow is true (used in Phase 1
// of parallel waves), EventToolStart is deferred for immediately-allowed calls
// until Phase 2 launches so an earlier Suspend leaves unstarted calls clean.
func (a *Agent) admitTool(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall, deferStartForAllow bool) (*admittedTool, ToolResult, error) {
	started := time.Now()
	t, ok := toolMap[call.Name]
	if !ok {
		a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
		return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}

	spec, call := prepareToolCall(ctx, t, call)
	startEmitted := false
	emitStart := func() {
		if !startEmitted {
			startEmitted = true
			a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
		}
	}
	if !deferStartForAllow {
		emitStart()
	}

	if InSubAgent(ctx) {
		if spec.Annotations.SubAgent {
			emitStart()
			return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "nested sub-agents are not allowed", IsError: true}), nil
		}
		if spec.Annotations.Interactive {
			emitStart()
			return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "interactive tools are disabled inside sub-agents", IsError: true}), nil
		}
	}

	gk, ap := a.live.getPermission(), a.approver
	if runAp, ok := RunApproverFromContext(ctx); ok {
		ap = runAp
	}
	decision, err := gk.Evaluate(ctx, call, spec)
	if err != nil {
		emitStart()
		return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "permission error: " + err.Error(), IsError: true}), nil
	}
	switch decision.Action {
	case PermissionAllow:
		return &admittedTool{
			tool:         t,
			spec:         spec,
			call:         call,
			started:      started,
			startEmitted: startEmitted,
		}, ToolResult{}, nil
	case PermissionDeny:
		emitStart()
		msg := decision.Reason
		if msg == "" {
			msg = "tool call denied by policy"
		}
		return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
	case PermissionAsk, PermissionPass:
		reason := decision.Reason
		if reason == "" {
			if decision.Action == PermissionPass {
				reason = "no permission policy matched"
			} else {
				reason = "requires interactive approval"
			}
		}
		emitStart()
		if InSubAgent(ctx) {
			return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "sub-agent runs autonomously without approval: " + reason, IsError: true}), nil
		}
		ok, aerr := ap.Approve(ctx, call, reason)
		if aerr != nil {
			if se, isSusp := AsSuspendError(aerr); isSusp {
				return nil, ToolResult{}, &internalSuspend{Kind: SuspendKindApproval, Err: se}
			}
			if rej, isRej := AsUserRejectionError(aerr); isRej {
				return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: rej.Error(), IsError: true}), nil
			}
			return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: aerr.Error(), IsError: true}), aerr
		}
		if !ok {
			return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "tool call rejected by user", IsError: true}), nil
		}
		return &admittedTool{
			tool:         t,
			spec:         spec,
			call:         call,
			started:      started,
			startEmitted: startEmitted,
		}, ToolResult{}, nil
	default:
		emitStart()
		msg := fmt.Sprintf("invalid permission action %q", decision.Action)
		return nil, a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
	}
}

func (a *Agent) executeTool(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall, usageAcc *usageAccumulator) (ToolResult, error, bool) {
	adm, immRes, immErr := a.admitTool(ctx, sessionID, step, toolMap, call, false)
	if immErr != nil || adm == nil {
		return immRes, immErr, false
	}
	res, err := a.executeToolBody(ctx, sessionID, step, adm.started, adm.tool, adm.spec, adm.call, usageAcc)
	return res, err, true
}

func (a *Agent) executeToolApproved(ctx context.Context, sessionID string, step int, toolMap map[string]Tool, call ToolCall, usageAcc *usageAccumulator) (ToolResult, error) {
	started := time.Now()
	t, ok := toolMap[call.Name]
	if !ok {
		a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
		return a.finishTool(ctx, sessionID, step, started, ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}
	spec, call := prepareToolCall(ctx, t, call)
	a.emit(ctx, Event{Type: EventToolStart, SessionID: sessionID, Step: step, ToolCall: &call})
	return a.executeToolBody(withApprovedCall(ctx), sessionID, step, started, t, spec, call, usageAcc)
}

func (a *Agent) executeToolBody(ctx context.Context, sessionID string, step int, started time.Time, t Tool, spec ToolSpec, call ToolCall, usageAcc *usageAccumulator) (ToolResult, error) {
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
		parentWorkspace: ParentWorkspace{
			Cwd:               a.cwd,
			ExtraWritableDirs: a.extraWritableDirs,
			ReadOnlyDirs:      a.readOnlyDirs,
		},
	})
	var cancel context.CancelFunc
	// Sub-agents manage their own multi-step lifetime (MaxSteps/MaxDuration/inner toolTimeout)
	// and interactive tools wait on human input; neither should be aborted by the single-call toolTimeout.
	if a.toolTimeout > 0 && !spec.Annotations.SubAgent && !spec.Annotations.Interactive {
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
			errMsg = errMsg[:AlignUTF8End(errMsg, 200)]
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
