package compact

import (
	"context"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// ActiveWindowRecords returns the record sequence currently visible to the LLM:
// if a RecordCompact exists, it returns [lastCompact] followed by its preserved KeepFrom tail
// and all subsequent records (in chronological order), excluding already-compacted older records.
func ActiveWindowRecords(records []runtime.Record) []runtime.Record {
	return runtime.ActiveWindowRecords(records)
}

// DefaultHistoryView projects linear session records into a cache-friendly,
// sanitized Message slice ready for LLM requests.
func DefaultHistoryView(_ context.Context, records []runtime.Record) ([]runtime.Message, error) {
	return projectRecords(records), nil
}

func projectRecords(records []runtime.Record) []runtime.Message {
	if len(records) == 0 {
		return nil
	}

	lastCompact, keepFrom := runtime.CompactWindowBounds(records)

	var out []runtime.Message
	emit := func(r runtime.Record) {
		switch r.Kind {
		case runtime.RecordCompact:
			if strings.TrimSpace(r.Summary) != "" {
				out = append(out, runtime.Message{
					Role:      runtime.RoleUser,
					Blocks:    []runtime.ContentBlock{runtime.TextBlock("[Conversation checkpoint]\n" + r.Summary)},
					CreatedAt: r.CreatedAt,
				})
			}
		case runtime.RecordMessage:
			if r.Message == nil {
				return
			}
			out = append(out, *r.Message)
		}
	}

	if lastCompact >= 0 {
		emit(records[lastCompact])
	}
	for i := keepFrom; i < len(records); i++ {
		if i == lastCompact {
			continue
		}
		emit(records[i])
	}
	return sanitizeHistory(out)
}

func sanitizeHistory(msgs []runtime.Message) []runtime.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]runtime.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == runtime.RoleTool {
			continue
		}
		out = append(out, m)
		if m.Role != runtime.RoleAssistant {
			continue
		}
		calls := m.ToolCalls()
		if len(calls) == 0 {
			continue
		}
		expected := make(map[string]runtime.ToolCall, len(calls))
		for _, c := range calls {
			expected[c.ID] = c
		}
		seen := make(map[string]bool, len(calls))
		var toolBlocks []runtime.ContentBlock
		for i+1 < len(msgs) && msgs[i+1].Role == runtime.RoleTool {
			i++
			for _, b := range msgs[i].Blocks {
				if b.Type == runtime.BlockToolResult && b.ToolResult != nil {
					if _, ok := expected[b.ToolResult.ToolCallID]; ok && !seen[b.ToolResult.ToolCallID] {
						seen[b.ToolResult.ToolCallID] = true
						toolBlocks = append(toolBlocks, b)
					}
				}
			}
		}
		for _, c := range calls {
			if !seen[c.ID] {
				tr := runtime.ToolResult{
					ToolCallID: c.ID,
					Name:       c.Name,
					Content:    "[tool execution interrupted]",
					IsError:    true,
				}
				toolBlocks = append(toolBlocks, runtime.ContentBlock{Type: runtime.BlockToolResult, ToolResult: &tr})
			}
		}
		if len(toolBlocks) > 0 {
			out = append(out, runtime.Message{
				Role:      runtime.RoleTool,
				Blocks:    toolBlocks,
				CreatedAt: m.CreatedAt,
			})
		}
	}
	return out
}
