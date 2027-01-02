package tool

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

func buildBatchResult(calls []runtime.ToolCall, blocks []runtime.ContentBlock, parallelUsed int) runtime.BatchResult {
	errCount := 0
	var usage runtime.Usage
	for _, b := range blocks {
		if b.ToolResult != nil {
			if b.ToolResult.IsError {
				errCount++
			}
			if b.ToolResult.Usage != nil {
				usage.Add(*b.ToolResult.Usage)
			}
		}
	}
	callCount := len(calls)
	if callCount == 0 {
		callCount = len(blocks)
	}
	if callCount == 0 || parallelUsed < 0 {
		parallelUsed = 0
	}
	return runtime.BatchResult{
		Calls:  calls,
		Blocks: blocks,
		Stats: runtime.BatchStats{
			Calls:        callCount,
			Errors:       errCount,
			ParallelUsed: parallelUsed,
		},
		Usage: usage,
	}
}
