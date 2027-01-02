package tool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// ToolResolver resolves the active step's ToolSpecs and name->Tool map.
type ToolResolver func(ctx context.Context, step int) ([]runtime.ToolSpec, map[string]runtime.Tool, error)

// RunnerConfig wires a tool Runner to its tool resolver, permission/approval
// boundary, interceptors, concurrency/timeout budgets, and interrupt probe.
type RunnerConfig struct {
	Resolve         ToolResolver
	Permission      func() runtime.PermissionChecker
	Approver        runtime.Approver
	Interceptors    []runtime.ToolInterceptor
	MaxConcurrency  int
	Timeout         time.Duration
	DisallowSuspend bool
	HasInterrupt    func() bool
	Truncator       OutputTruncator
}

// Runner implements runtime.ToolRunner and runtime.BatchResumer structurally
// using runtime port contracts.
type Runner struct {
	cfg RunnerConfig
}

// NewRunner constructs a configured two-phase wave tool Runner.
func NewRunner(cfg RunnerConfig) *Runner {
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = runtime.DefaultMaxToolConcurrency
	}
	if cfg.Truncator == nil {
		cfg.Truncator = OutputTruncatorFunc(DefaultOutputTruncator)
	}
	return &Runner{cfg: cfg}
}

// Specs returns the ordered ToolSpecs available for step.
func (r *Runner) Specs(ctx context.Context, step int) ([]runtime.ToolSpec, error) {
	if r == nil || r.cfg.Resolve == nil {
		return nil, nil
	}
	specs, _, err := r.cfg.Resolve(ctx, step)
	return specs, err
}

// RunBatch executes calls in contiguous parallel-safe waves separated by
// exclusive serial barriers.
//
// Each parallel wave runs in two phases:
//  1. Sequential admission: prepareToolCall, permission evaluation, and
//     interactive/async approval run in call order so approval UIs never race
//     and Suspend captures exact boundaries.
//  2. Concurrent execution: admitted calls execute in parallel bounded by MaxConcurrency.
func (r *Runner) RunBatch(ctx context.Context, step int, assistantMsgID string, calls []runtime.ToolCall) (runtime.BatchResult, error) {
	var tools map[string]runtime.Tool
	if r.cfg.Resolve != nil {
		var err error
		_, tools, err = r.cfg.Resolve(ctx, step)
		if err != nil {
			return runtime.BatchResult{}, err
		}
	}
	return r.executeBatch(ctx, step, assistantMsgID, tools, calls, nil)
}

func skippedSteerResult(call runtime.ToolCall) runtime.ToolResult {
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       call.Name,
		Content:    "skipped: superseded by user steering message",
		IsError:    true,
	}
}

func (r *Runner) executeBatch(
	ctx context.Context,
	step int,
	assistantMsgID string,
	tools map[string]runtime.Tool,
	calls []runtime.ToolCall,
	preApproved map[string]bool,
) (runtime.BatchResult, error) {
	results := make([]runtime.ToolResult, len(calls))
	errs := make([]error, len(calls))
	order := make([]string, len(calls))
	for i, c := range calls {
		order[i] = c.ID
	}

	limit := r.cfg.MaxConcurrency
	if limit <= 0 {
		limit = runtime.DefaultMaxToolConcurrency
	}
	hasInterrupt := r.cfg.HasInterrupt
	if hasInterrupt == nil {
		hasInterrupt = func() bool { return false }
	}

	parallel := make([]bool, len(calls))
	for i, c := range calls {
		parallel[i] = isParallelTool(ctx, tools[c.Name], c)
	}

	maxParallel := 0
	var firstFatalErr error
	for i := 0; i < len(calls); {
		if hasInterrupt() {
			for j := i; j < len(calls); j++ {
				results[j] = skippedSteerResult(calls[j])
			}
			break
		}

		end := i
		for end < len(calls) && parallel[end] {
			end++
		}

		if end-i > 1 {
			type admittedItem struct {
				admittedTool
				pos      int
				approved bool
			}
			var admitted []admittedItem
			resolvedInAdmission := make([]bool, end-i)

			// Phase 1: Sequential admission.
			for pos := i; pos < end; pos++ {
				if hasInterrupt() {
					for j := pos; j < len(calls); j++ {
						results[j] = skippedSteerResult(calls[j])
					}
					end = len(calls)
					break
				}
				if err := ctx.Err(); err != nil {
					results[pos] = runtime.ToolResult{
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
						results[j] = runtime.ToolResult{
							ToolCallID: calls[j].ID,
							Name:       calls[j].Name,
							Content:    "skipped: earlier tool call aborted",
							IsError:    true,
						}
					}
					break
				}

				if preApproved[calls[pos].ID] {
					t, ok := tools[calls[pos].Name]
					if !ok {
						results[pos] = finishTool(ctx, step, time.Now(), runtime.ToolResult{
							ToolCallID: calls[pos].ID,
							Name:       calls[pos].Name,
							Content:    "unknown tool: " + calls[pos].Name,
							IsError:    true,
						})
						resolvedInAdmission[pos-i] = true
						continue
					}
					spec, prepared := prepareToolCall(ctx, t, calls[pos])
					admitted = append(admitted, admittedItem{
						admittedTool: admittedTool{
							tool:         t,
							spec:         spec,
							call:         prepared,
							started:      time.Now(),
							startEmitted: true, // emitted prior to suspension
						},
						pos:      pos,
						approved: true,
					})
					continue
				}

				adm, immRes, immErr := r.admitTool(ctx, step, tools, calls[pos], true)
				if immErr != nil {
					var isusp *internalSuspend
					if errors.As(immErr, &isusp) {
						completed := make([]runtime.ToolResult, 0, i+(pos-i))
						completed = append(completed, results[:i]...)
						for prev := i; prev < pos; prev++ {
							if resolvedInAdmission[prev-i] {
								completed = append(completed, results[prev])
							}
						}
						var remaining []runtime.ToolCall
						var approvedIDs []string
						for _, item := range admitted {
							remaining = append(remaining, calls[item.pos])
							if item.startEmitted {
								approvedIDs = append(approvedIDs, calls[item.pos].ID)
							}
						}
						for j := pos + 1; j < len(calls); j++ {
							remaining = append(remaining, calls[j])
							if preApproved[calls[j].ID] {
								approvedIDs = append(approvedIDs, calls[j].ID)
							}
						}
						return runtime.BatchResult{
							Pending: makePendingBatch(assistantMsgID, isusp, calls[pos], completed, remaining, approvedIDs, order, maxParallel),
						}, nil
					}
					results[pos] = immRes
					errs[pos] = immErr
					resolvedInAdmission[pos-i] = true
					firstFatalErr = immErr
					for j := pos + 1; j < len(calls); j++ {
						results[j] = runtime.ToolResult{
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
					admittedTool: *adm,
					pos:          pos,
				})
			}

			if firstFatalErr != nil {
				for _, item := range admitted {
					res := runtime.ToolResult{
						ToolCallID: item.call.ID,
						Name:       item.call.Name,
						Content:    "skipped: earlier tool call aborted",
						IsError:    true,
					}
					if item.startEmitted {
						results[item.pos] = finishTool(ctx, step, item.started, res)
					} else {
						results[item.pos] = res
					}
				}
				break
			}

			// Phase 2: Bounded concurrent execution.
			if len(admitted) > 0 {
				sem := make(chan struct{}, limit)
				var started atomic.Int32
				var wg sync.WaitGroup
				for _, item := range admitted {
					wg.Add(1)
					go func(it admittedItem) {
						defer wg.Done()
						cancelItem := func(cerr error) {
							res := runtime.ToolResult{
								ToolCallID: it.call.ID,
								Name:       it.call.Name,
								Content:    cerr.Error(),
								IsError:    true,
							}
							if it.startEmitted {
								results[it.pos] = finishTool(ctx, step, it.started, res)
							} else {
								results[it.pos] = res
							}
							errs[it.pos] = cerr
						}
						if cerr := ctx.Err(); cerr != nil {
							cancelItem(cerr)
							return
						}
						select {
						case sem <- struct{}{}:
							defer func() { <-sem }()
							if cerr := ctx.Err(); cerr != nil {
								cancelItem(cerr)
								return
							}
							if hasInterrupt() {
								res := skippedSteerResult(it.call)
								if it.startEmitted {
									results[it.pos] = finishTool(ctx, step, it.started, res)
								} else {
									results[it.pos] = res
								}
								return
							}
							started.Add(1)
							if !it.startEmitted {
								it.started = time.Now()
								runtime.Emit(ctx, runtime.Event{Type: runtime.EventToolStart, Step: step, ToolCall: &it.call})
							}
							execCtx := ctx
							if it.approved {
								execCtx = runtime.WithApprovedCall(ctx)
							}
							res, isusp := r.executeToolBody(execCtx, step, it.started, it.tool, it.spec, it.call)
							results[it.pos] = res
							if isusp != nil {
								errs[it.pos] = isusp
							}
						case <-ctx.Done():
							cancelItem(ctx.Err())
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
					results[j] = runtime.ToolResult{
						ToolCallID: calls[j].ID,
						Name:       calls[j].Name,
						Content:    "skipped: earlier tool call aborted",
						IsError:    true,
					}
				}
				break
			}
			if firstSuspIdx >= 0 {
				completed := make([]runtime.ToolResult, 0, i+(end-i)-1)
				completed = append(completed, results[:i]...)
				var remaining []runtime.ToolCall
				var approvedIDs []string
				for pos := i; pos < end; pos++ {
					if pos == firstSuspIdx {
						continue
					}
					if errs[pos] == nil {
						completed = append(completed, results[pos])
					} else {
						remaining = append(remaining, calls[pos])
						approvedIDs = append(approvedIDs, calls[pos].ID)
					}
				}
				for j := end; j < len(calls); j++ {
					remaining = append(remaining, calls[j])
					if preApproved[calls[j].ID] {
						approvedIDs = append(approvedIDs, calls[j].ID)
					}
				}
				return runtime.BatchResult{
					Pending: makePendingBatch(assistantMsgID, firstSusp, calls[firstSuspIdx], completed, remaining, approvedIDs, order, maxParallel),
				}, nil
			}
			i = end
			continue
		}

		// Sequential execution for a single parallel-safe call or exclusive barrier call.
		call := calls[i]
		if err := ctx.Err(); err != nil {
			results[i] = runtime.ToolResult{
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
		results[i], errs[i], executed = r.executeTool(ctx, step, tools, call, preApproved[call.ID])
		if executed && maxParallel < 1 {
			maxParallel = 1
		}
		if errs[i] != nil {
			var isusp *internalSuspend
			if errors.As(errs[i], &isusp) {
				completed := append([]runtime.ToolResult(nil), results[:i]...)
				remaining := append([]runtime.ToolCall(nil), calls[i+1:]...)
				var approvedIDs []string
				for _, rem := range remaining {
					if preApproved[rem.ID] {
						approvedIDs = append(approvedIDs, rem.ID)
					}
				}
				return runtime.BatchResult{
					Pending: makePendingBatch(assistantMsgID, isusp, call, completed, remaining, approvedIDs, order, maxParallel),
				}, nil
			}
			firstFatalErr = errs[i]
			for j := i + 1; j < len(calls); j++ {
				results[j] = runtime.ToolResult{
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

	blocks := make([]runtime.ContentBlock, len(results))
	for i := range results {
		res := results[i]
		blocks[i] = runtime.ContentBlock{Type: runtime.BlockToolResult, ToolResult: &res}
	}
	outcome := buildBatchResult(calls, blocks, maxParallel)
	if firstFatalErr != nil {
		return outcome, firstFatalErr
	}
	return outcome, nil
}

type internalSuspend struct {
	Kind runtime.SuspendKind
	Err  *runtime.SuspendError
}

func (s *internalSuspend) Error() string { return s.Err.Error() }

func makePendingBatch(
	assistantMsgID string,
	isusp *internalSuspend,
	call runtime.ToolCall,
	completed []runtime.ToolResult,
	remaining []runtime.ToolCall,
	approvedIDs []string,
	order []string,
	parallelUsed int,
) *runtime.PendingBatch {
	return &runtime.PendingBatch{
		Action: runtime.PendingAction{
			Kind:           isusp.Kind,
			ToolCall:       call,
			Reason:         isusp.Err.Reason,
			Payload:        isusp.Err.Payload,
			AssistantMsgID: assistantMsgID,
		},
		Completed:     completed,
		Remaining:     remaining,
		ApprovedIDs:   approvedIDs,
		OriginalOrder: order,
		ParallelUsed:  parallelUsed,
	}
}
