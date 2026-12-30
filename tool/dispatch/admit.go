package dispatch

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

func admitTool(ctx context.Context, req runtime.ToolDispatchRequest, call runtime.ToolCall, deferStartForAllow bool) (*admittedTool, runtime.ToolResult, error) {
	started := time.Now()
	t, ok := req.Tools[call.Name]
	if !ok {
		emitEvent(req.Emit, runtime.Event{Type: runtime.EventToolStart, SessionID: req.SessionID, Step: req.Step, ToolCall: &call})
		return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}

	spec, call := prepareToolCall(ctx, t, call)
	startEmitted := false
	emitStart := func() {
		if !startEmitted {
			startEmitted = true
			emitEvent(req.Emit, runtime.Event{Type: runtime.EventToolStart, SessionID: req.SessionID, Step: req.Step, ToolCall: &call})
		}
	}
	if !deferStartForAllow {
		emitStart()
	}

	if runtime.InSubAgent(ctx) {
		if spec.Annotations.SubAgent {
			emitStart()
			return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "nested sub-agents are not allowed", IsError: true}), nil
		}
		if spec.Annotations.Interactive {
			emitStart()
			return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "interactive tools are disabled inside sub-agents", IsError: true}), nil
		}
		if spec.Annotations.Destructive {
			emitStart()
			return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "destructive tools are disabled inside sub-agents", IsError: true}), nil
		}
	}

	gk := req.Permission
	if gk == nil {
		gk = runtime.PermissionCheckerFunc(runtime.DefaultPermissionChecker)
	}
	ap := req.Approver
	if ap == nil {
		ap = runtime.DenyApprover()
	}
	decision, err := gk.Evaluate(ctx, call, spec)
	if err != nil {
		emitStart()
		return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "permission error: " + err.Error(), IsError: true}), nil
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
		return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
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
		if runtime.InSubAgent(ctx) {
			return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "sub-agent runs autonomously without approval: " + reason, IsError: true}), nil
		}
		ok, aerr := ap.Approve(ctx, call, reason)
		if aerr != nil {
			if se, isSusp := runtime.AsSuspendError(aerr); isSusp {
				return nil, runtime.ToolResult{}, &internalSuspend{Kind: runtime.SuspendKindApproval, Err: se}
			}
			if rej, isRej := runtime.AsUserRejectionError(aerr); isRej {
				return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: rej.Error(), IsError: true}), nil
			}
			return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: aerr.Error(), IsError: true}), aerr
		}
		if !ok {
			return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "tool call rejected by user", IsError: true}), nil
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
		msg := fmt.Sprintf("invalid permission action %q", decision.Action)
		return nil, finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true}), nil
	}
}

func (d *Dispatcher) executeTool(ctx context.Context, req runtime.ToolDispatchRequest, call runtime.ToolCall) (runtime.ToolResult, error, bool) {
	adm, immRes, immErr := admitTool(ctx, req, call, false)
	if immErr != nil || adm == nil {
		return immRes, immErr, false
	}
	res, err := d.executeToolBody(ctx, req, adm.started, adm.tool, adm.spec, adm.call)
	return res, err, true
}

func (d *Dispatcher) executeToolApproved(ctx context.Context, req runtime.ToolDispatchRequest, call runtime.ToolCall) (runtime.ToolResult, error) {
	started := time.Now()
	t, ok := req.Tools[call.Name]
	if !ok {
		emitEvent(req.Emit, runtime.Event{Type: runtime.EventToolStart, SessionID: req.SessionID, Step: req.Step, ToolCall: &call})
		return finishTool(req, started, runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: fmt.Sprintf("unknown tool: %s", call.Name), IsError: true}), nil
	}
	spec, call := prepareToolCall(ctx, t, call)
	emitEvent(req.Emit, runtime.Event{Type: runtime.EventToolStart, SessionID: req.SessionID, Step: req.Step, ToolCall: &call})
	return d.executeToolBody(runtime.WithApprovedCall(ctx), req, started, t, spec, call)
}

func (d *Dispatcher) executeToolBody(ctx context.Context, req runtime.ToolDispatchRequest, started time.Time, t runtime.Tool, spec runtime.ToolSpec, call runtime.ToolCall) (runtime.ToolResult, error) {
	execFn := runtime.ToolExecFunc(t.Execute)
	for i := len(req.Interceptors) - 1; i >= 0; i-- {
		execFn = req.Interceptors[i](execFn)
	}

	toolCtx := runtime.WithToolExecutionHooks(ctx, runtime.ToolExecutionHooks{
		SessionID:      req.SessionID,
		Step:           req.Step,
		ToolCallID:     call.ID,
		ToolName:       call.Name,
		Emit:           req.Emit,
		AddSubUsage:    req.AddSubUsage,
		BudgetExceeded: req.BudgetExceeded,
	})
	var cancel context.CancelFunc
	if req.Timeout > 0 && !spec.Annotations.SubAgent && !spec.Annotations.Interactive {
		toolCtx, cancel = context.WithTimeout(toolCtx, req.Timeout)
		defer cancel()
	}

	res, err := invokeToolSafely(toolCtx, execFn, call)
	if err != nil {
		if se, isSusp := runtime.AsSuspendError(err); isSusp {
			if runtime.InSubAgent(ctx) {
				msg := strings.TrimSpace(se.Reason)
				if msg == "" {
					msg = "tool attempted interactive suspension"
				}
				res = runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: "sub-agent cannot suspend for interactive input: " + msg, IsError: true}
			} else {
				return runtime.ToolResult{}, &internalSuspend{Kind: runtime.SuspendKindTool, Err: se}
			}
		} else {
			res = runtime.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: err.Error(), IsError: true}
		}
	}
	if res.ToolCallID == "" {
		res.ToolCallID = call.ID
	}
	if res.Name == "" {
		res.Name = call.Name
	}
	return finishTool(req, started, d.truncateResult(call.Name, res)), nil
}

func (d *Dispatcher) truncateResult(toolName string, res runtime.ToolResult) runtime.ToolResult {
	truncator := d.truncator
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

func finishTool(req runtime.ToolDispatchRequest, started time.Time, res runtime.ToolResult) runtime.ToolResult {
	emitEvent(req.Emit, runtime.Event{
		Type:       runtime.EventToolEnd,
		SessionID:  req.SessionID,
		Step:       req.Step,
		ToolResult: &res,
		DurationMs: time.Since(started).Milliseconds(),
	})
	return res
}

func emitEvent(emit func(runtime.Event), ev runtime.Event) {
	if emit != nil {
		emit(ev)
	}
}
