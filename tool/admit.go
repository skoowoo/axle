package tool

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/skoowoo/axle/runtime"
)

func isReadOnlyTool(ctx context.Context, t runtime.Tool, call runtime.ToolCall) bool {
	if t == nil {
		return false
	}
	if t.Spec().ReadOnly {
		return true
	}
	if cls, ok := t.(runtime.ReadOnlyClassifier); ok {
		return cls.IsReadOnlyCall(ctx, call)
	}
	return false
}

func isParallelTool(ctx context.Context, t runtime.Tool, call runtime.ToolCall) bool {
	if t == nil {
		return false
	}
	spec := t.Spec()
	if spec.Annotations.Interactive {
		return false
	}
	switch spec.Annotations.Concurrency {
	case runtime.ToolConcurrencyDefault:
		return isReadOnlyTool(ctx, t, call)
	case runtime.ToolConcurrencyParallel:
		return true
	case runtime.ToolConcurrencyExclusive:
		return false
	default:
		return false
	}
}

func prepareToolCall(ctx context.Context, t runtime.Tool, call runtime.ToolCall) (runtime.ToolSpec, runtime.ToolCall) {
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
	if ri, ok := t.(runtime.ResourceInspector); ok {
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
	tool         runtime.Tool
	spec         runtime.ToolSpec
	call         runtime.ToolCall
	started      time.Time
	startEmitted bool
}

// DefaultPermissionChecker allows statically ReadOnly tools and asks approval for all others.
func DefaultPermissionChecker(_ context.Context, call runtime.ToolCall, spec runtime.ToolSpec) (runtime.PermissionDecision, error) {
	if spec.ReadOnly {
		return runtime.PermissionDecision{Action: runtime.PermissionAllow}, nil
	}
	return runtime.PermissionDecision{Action: runtime.PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
}

func (r *Runner) effectivePermission() runtime.PermissionChecker {
	if r.cfg.Permission != nil {
		if p := r.cfg.Permission(); p != nil {
			return p
		}
	}
	return runtime.PermissionCheckerFunc(DefaultPermissionChecker)
}

func (r *Runner) effectiveApprover(ctx context.Context) runtime.Approver {
	if ap, ok := runtime.RunApproverFromContext(ctx); ok {
		return ap
	}
	if r.cfg.Approver != nil {
		return r.cfg.Approver
	}
	return runtime.DenyApprover()
}

func (r *Runner) admitTool(
	ctx context.Context,
	step int,
	tools map[string]runtime.Tool,
	call runtime.ToolCall,
	deferStartForAllow bool,
) (*admittedTool, runtime.ToolResult, error) {
	started := time.Now()
	t, ok := tools[call.Name]
	if !ok {
		runtime.Emit(ctx, runtime.Event{Type: runtime.EventToolStart, Step: step, ToolCall: &call})
		return nil, finishTool(ctx, step, started, runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    fmt.Sprintf("unknown tool: %s", call.Name),
			IsError:    true,
		}), nil
	}

	spec, call := prepareToolCall(ctx, t, call)
	startEmitted := false
	emitStart := func() {
		if !startEmitted {
			startEmitted = true
			runtime.Emit(ctx, runtime.Event{Type: runtime.EventToolStart, Step: step, ToolCall: &call})
		}
	}
	if !deferStartForAllow {
		emitStart()
	}

	gk := r.effectivePermission()
	ap := r.effectiveApprover(ctx)
	decision, err := gk.Evaluate(ctx, call, spec)
	if err != nil {
		emitStart()
		return nil, finishTool(ctx, step, started, runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    "permission error: " + err.Error(),
			IsError:    true,
		}), nil
	}
	switch decision.Action {
	case runtime.PermissionAllow:
		return &admittedTool{
			tool:         t,
			spec:         spec,
			call:         call,
			started:      started,
			startEmitted: startEmitted,
		}, runtime.ToolResult{}, nil
	case runtime.PermissionDeny:
		emitStart()
		msg := decision.Reason
		if msg == "" {
			msg = "tool call denied by policy"
		}
		return nil, finishTool(ctx, step, started, runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    msg,
			IsError:    true,
		}), nil
	case runtime.PermissionAsk, runtime.PermissionPass:
		reason := decision.Reason
		if reason == "" {
			if decision.Action == runtime.PermissionPass {
				reason = "no permission policy matched"
			} else {
				reason = "requires interactive approval"
			}
		}
		emitStart()
		ok, aerr := ap.Approve(runtime.WithToolCallID(ctx, call.ID), call, reason)
		if aerr != nil {
			if se, isSusp := runtime.AsSuspendError(aerr); isSusp {
				if r.cfg.DisallowSuspend {
					return nil, finishTool(ctx, step, started, runtime.ToolResult{
						ToolCallID: call.ID,
						Name:       call.Name,
						Content:    "autonomous run cannot suspend for approval: " + reason,
						IsError:    true,
					}), nil
				}
				return nil, runtime.ToolResult{}, &internalSuspend{Kind: runtime.SuspendKindApproval, Err: se}
			}
			if rej, isRej := runtime.AsUserRejectionError(aerr); isRej {
				return nil, finishTool(ctx, step, started, runtime.ToolResult{
					ToolCallID: call.ID,
					Name:       call.Name,
					Content:    rej.Error(),
					IsError:    true,
				}), nil
			}
			return nil, finishTool(ctx, step, started, runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       call.Name,
				Content:    aerr.Error(),
				IsError:    true,
			}), aerr
		}
		if !ok {
			return nil, finishTool(ctx, step, started, runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       call.Name,
				Content:    "tool call rejected by user",
				IsError:    true,
			}), nil
		}
		return &admittedTool{
			tool:         t,
			spec:         spec,
			call:         call,
			started:      started,
			startEmitted: startEmitted,
		}, runtime.ToolResult{}, nil
	default:
		emitStart()
		return nil, finishTool(ctx, step, started, runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    fmt.Sprintf("invalid permission action %q", decision.Action),
			IsError:    true,
		}), nil
	}
}

func (r *Runner) executeTool(ctx context.Context, step int, tools map[string]runtime.Tool, call runtime.ToolCall, preApproved bool) (runtime.ToolResult, error, bool) {
	if preApproved {
		res, isusp := r.executeToolApproved(ctx, step, tools, call)
		if isusp != nil {
			return res, isusp, true
		}
		return res, nil, true
	}
	adm, immRes, immErr := r.admitTool(ctx, step, tools, call, false)
	if immErr != nil || adm == nil {
		return immRes, immErr, false
	}
	res, isusp := r.executeToolBody(ctx, step, adm.started, adm.tool, adm.spec, adm.call)
	if isusp != nil {
		return res, isusp, true
	}
	return res, nil, true
}

// executeToolApproved runs a call that was already admitted (and had its
// EventToolStart emitted prior to suspension). Only *internalSuspend can be returned.
func (r *Runner) executeToolApproved(ctx context.Context, step int, tools map[string]runtime.Tool, call runtime.ToolCall) (runtime.ToolResult, *internalSuspend) {
	started := time.Now()
	t, ok := tools[call.Name]
	if !ok {
		return finishTool(ctx, step, started, runtime.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    fmt.Sprintf("unknown tool: %s", call.Name),
			IsError:    true,
		}), nil
	}
	spec, call := prepareToolCall(ctx, t, call)
	return r.executeToolBody(runtime.WithApprovedCall(ctx), step, started, t, spec, call)
}

func (r *Runner) executeToolBody(
	ctx context.Context,
	step int,
	started time.Time,
	t runtime.Tool,
	spec runtime.ToolSpec,
	call runtime.ToolCall,
) (runtime.ToolResult, *internalSuspend) {
	execFn := runtime.ToolExecFunc(t.Execute)
	for i := len(r.cfg.Interceptors) - 1; i >= 0; i-- {
		if r.cfg.Interceptors[i] != nil {
			execFn = r.cfg.Interceptors[i](execFn)
		}
	}

	toolCtx := runtime.WithToolCallID(ctx, call.ID)
	var cancel context.CancelFunc
	if r.cfg.Timeout > 0 && !spec.Annotations.SubAgent && !spec.Annotations.Interactive {
		toolCtx, cancel = context.WithTimeout(toolCtx, r.cfg.Timeout)
		defer cancel()
	}

	res, err := invokeToolSafely(toolCtx, execFn, call)
	if err != nil {
		if se, isSusp := runtime.AsSuspendError(err); isSusp {
			if r.cfg.DisallowSuspend {
				msg := strings.TrimSpace(se.Reason)
				if msg == "" {
					msg = "tool attempted interactive suspension"
				}
				res = runtime.ToolResult{
					ToolCallID: call.ID,
					Name:       call.Name,
					Content:    "autonomous run cannot suspend for interactive input: " + msg,
					IsError:    true,
				}
			} else {
				return runtime.ToolResult{}, &internalSuspend{Kind: runtime.SuspendKindTool, Err: se}
			}
		} else {
			res = runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       call.Name,
				Content:    err.Error(),
				IsError:    true,
			}
		}
	}
	if res.ToolCallID == "" {
		res.ToolCallID = call.ID
	}
	if res.Name == "" {
		res.Name = call.Name
	}
	return finishTool(ctx, step, started, r.truncateResult(call.Name, res)), nil
}

func (r *Runner) truncateResult(toolName string, res runtime.ToolResult) runtime.ToolResult {
	truncator := r.cfg.Truncator
	if truncator == nil {
		truncator = OutputTruncatorFunc(DefaultOutputTruncator)
	}
	if res.Content != "" {
		res.Content = truncator.Truncate(toolName, res.Content)
	}
	for i := range res.Blocks {
		if res.Blocks[i].Type == runtime.BlockText && res.Blocks[i].Text != "" {
			res.Blocks[i].Text = truncator.Truncate(toolName, res.Blocks[i].Text)
		}
	}
	return res
}

func invokeToolSafely(ctx context.Context, fn runtime.ToolExecFunc, call runtime.ToolCall) (res runtime.ToolResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool %s panicked: %v", call.Name, r)
		}
	}()
	return fn(ctx, call)
}

func finishTool(ctx context.Context, step int, started time.Time, res runtime.ToolResult) runtime.ToolResult {
	runtime.Emit(ctx, runtime.Event{
		Type:       runtime.EventToolEnd,
		Step:       step,
		ToolResult: &res,
		DurationMs: time.Since(started).Milliseconds(),
	})
	return res
}
