package dispatch

import "github.com/skoowoo/axle/runtime"

func orderToolResultBlocks(completed map[string]runtime.ToolResult, order []string) []runtime.ContentBlock {
	seen := make(map[string]bool, len(completed))
	out := make([]runtime.ContentBlock, 0, len(completed))
	for _, id := range order {
		if r, ok := completed[id]; ok {
			rc := r
			out = append(out, runtime.ContentBlock{Type: runtime.BlockToolResult, ToolResult: &rc})
			seen[id] = true
		}
	}
	for id, r := range completed {
		if !seen[id] {
			rc := r
			out = append(out, runtime.ContentBlock{Type: runtime.BlockToolResult, ToolResult: &rc})
		}
	}
	return out
}

func buildToolBatchOutcome(calls []runtime.ToolCall, blocks []runtime.ContentBlock, parallelUsed int) runtime.ToolBatchOutcome {
	errCount := 0
	for _, b := range blocks {
		if b.ToolResult != nil && b.ToolResult.IsError {
			errCount++
		}
	}
	callCount := len(calls)
	if callCount == 0 {
		callCount = len(blocks)
	}
	if callCount == 0 || parallelUsed < 0 {
		parallelUsed = 0
	}
	return runtime.ToolBatchOutcome{
		Calls:  calls,
		Blocks: blocks,
		Stats: runtime.ToolBatchStats{
			Calls:        callCount,
			Errors:       errCount,
			ParallelUsed: parallelUsed,
		},
	}
}
