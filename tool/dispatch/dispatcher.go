// Package dispatch implements Axle's pure in-memory tool execution subsystem:
// two-phase parallel read-only wave scheduling, exclusive write barriers,
// permission/approval admission, panic recovery, output truncation, and
// Suspend/Resume batch continuation.
package dispatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skoowoo/axle/runtime"
)

// Dispatcher implements runtime.ToolDispatcher using Axle's two-phase wave scheduler.
type Dispatcher struct {
	truncator OutputTruncator
}

var _ runtime.ToolDispatcher = (*Dispatcher)(nil)

// Option configures a tool Dispatcher.
type Option func(*Dispatcher)

// WithTruncator overrides the default UTF-8 output truncator applied to tool results.
func WithTruncator(t OutputTruncator) Option {
	return func(d *Dispatcher) { d.truncator = t }
}

// New returns a ToolDispatcher implementing Axle's two-phase wave scheduler.
func New(opts ...Option) *Dispatcher {
	d := &Dispatcher{
		truncator: OutputTruncatorFunc(DefaultOutputTruncator),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	if d.truncator == nil {
		d.truncator = OutputTruncatorFunc(DefaultOutputTruncator)
	}
	return d
}

// ExecuteBatch partitions req.Calls into contiguous parallel-safe waves executed
// concurrently (bounded by req.MaxConcurrency) separated by exclusive serial
// barrier calls.
//
// Each parallel wave runs in two phases:
//  1. Sequential admission: prepareToolCall, permission evaluation, and any
//     interactive/async approval run in call order so approval UIs never race
//     and Suspend checkpoints capture exact boundaries.
//  2. Concurrent execution: admitted calls execute in parallel bounded by
//     MaxConcurrency.
func (d *Dispatcher) ExecuteBatch(ctx context.Context, req runtime.ToolDispatchRequest) (runtime.ToolBatchOutcome, *runtime.ToolSuspendSignal, error) {
	calls := req.Calls
	results := make([]runtime.ToolResult, len(calls))
	errs := make([]error, len(calls))
	order := make([]string, len(calls))
	for i, c := range calls {
		order[i] = c.ID
	}

	limit := req.MaxConcurrency
	if limit <= 0 {
		limit = runtime.DefaultMaxToolConcurrency
	}
	hasInterrupt := req.HasInterrupt
	if hasInterrupt == nil {
		hasInterrupt = func() bool { return false }
	}

	parallel := make([]bool, len(calls))
	for i, c := range calls {
		parallel[i] = isParallelTool(ctx, req.Tools[c.Name], c)
	}

	maxParallel := 0
	var firstFatalErr error
	for i := 0; i < len(calls); {
		if hasInterrupt() {
			for j := i; j < len(calls); j++ {
				results[j] = runtime.ToolResult{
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
				tool         runtime.Tool
				spec         runtime.ToolSpec
				call         runtime.ToolCall
				started      time.Time
				startEmitted bool
			}
			var admitted []admittedItem
			resolvedInAdmission := make([]bool, end-i)

			// Phase 1: Sequential admission (policy evaluation & approval in order).
			for pos := i; pos < end; pos++ {
				if hasInterrupt() {
					for j := pos; j < len(calls); j++ {
						results[j] = runtime.ToolResult{
							ToolCallID: calls[j].ID,
							Name:       calls[j].Name,
							Content:    "skipped: superseded by user steering message",
						}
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

				adm, immRes, immErr := admitTool(ctx, req, calls[pos], true)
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
						for _, item := range admitted {
							remaining = append(remaining, calls[item.pos])
						}
						remaining = append(remaining, calls[pos+1:]...)
						return runtime.ToolBatchOutcome{}, &runtime.ToolSuspendSignal{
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
					pos:          pos,
					tool:         adm.tool,
					spec:         adm.spec,
					call:         adm.call,
					started:      adm.started,
					startEmitted: adm.startEmitted,
				})
			}

			if firstFatalErr != nil {
				for _, item := range admitted {
					results[item.pos] = runtime.ToolResult{
						ToolCallID: item.call.ID,
						Name:       item.call.Name,
						Content:    "skipped: earlier tool call aborted",
						IsError:    true,
					}
				}
				break
			}

			// Phase 2: Concurrent execution of admitted calls bounded by MaxConcurrency.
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
							if hasInterrupt() {
								res := runtime.ToolResult{
									ToolCallID: it.call.ID,
									Name:       it.call.Name,
									Content:    "skipped: superseded by user steering message",
								}
								if it.startEmitted {
									results[it.pos] = finishTool(req, time.Now(), res)
								} else {
									results[it.pos] = res
								}
								return
							}
							started.Add(1)
							it.started = time.Now()
							if !it.startEmitted {
								emitEvent(req.Emit, runtime.Event{Type: runtime.EventToolStart, SessionID: req.SessionID, Step: req.Step, ToolCall: &it.call})
							}
							results[it.pos], errs[it.pos] = d.executeToolBody(ctx, req, it.started, it.tool, it.spec, it.call)
						case <-ctx.Done():
							res := runtime.ToolResult{
								ToolCallID: it.call.ID,
								Name:       it.call.Name,
								Content:    ctx.Err().Error(),
								IsError:    true,
							}
							if it.startEmitted {
								results[it.pos] = finishTool(req, time.Now(), res)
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
				return runtime.ToolBatchOutcome{}, &runtime.ToolSuspendSignal{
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
		results[i], errs[i], executed = d.executeTool(ctx, req, call)
		if executed && maxParallel < 1 {
			maxParallel = 1
		}
		if errs[i] != nil {
			var isusp *internalSuspend
			if errors.As(errs[i], &isusp) {
				completed := append([]runtime.ToolResult(nil), results[:i]...)
				remaining := append([]runtime.ToolCall(nil), calls[i+1:]...)
				return runtime.ToolBatchOutcome{}, &runtime.ToolSuspendSignal{
					Kind:          isusp.Kind,
					Call:          call,
					Err:           isusp.Err,
					Completed:     completed,
					Remaining:     remaining,
					OriginalOrder: order,
					ParallelUsed:  maxParallel,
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
		r := results[i]
		blocks[i] = runtime.ContentBlock{Type: runtime.BlockToolResult, ToolResult: &r}
	}
	outcome := buildToolBatchOutcome(calls, blocks, maxParallel)
	if firstFatalErr != nil {
		return outcome, nil, firstFatalErr
	}
	return outcome, nil, nil
}

type internalSuspend struct {
	Kind runtime.SuspendKind
	Err  *runtime.SuspendError
}

func (s *internalSuspend) Error() string { return s.Err.Error() }
