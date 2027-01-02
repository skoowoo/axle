package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/runtime"
)

// On-disk JSONL meta keys.
const (
	MetaKeySessionID = "sessionId"
	MetaKeyCwd       = "cwd"
	MetaKeyModel     = "model"
	MetaKeyTitle     = "title"
)

func metaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	v, _ := meta[key].(string)
	return v
}

// HasCompactedRecords reports whether records contain a non-empty compaction checkpoint.
func HasCompactedRecords(records []runtime.Record) bool {
	for _, r := range records {
		if r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != "" {
			return true
		}
	}
	return false
}

// AppendRecord populates missing record metadata (ID, CreatedAt, Seq),
// appends rec to st, and returns the updated records slice with the exact
// metadata persisted to the store.
func AppendRecord(ctx context.Context, st runtime.SessionStore, sessionID string, records []runtime.Record, rec runtime.Record) ([]runtime.Record, error) {
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = uuid.NewString()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now()
	}
	if rec.Seq <= 0 {
		rec.Seq = nextRecordSeq(records)
	}
	if err := st.Append(ctx, sessionID, rec); err != nil {
		return records, err
	}
	return append(records, rec), nil
}

// ResolveRecordID matches an exact record ID or unique ID prefix against records.
func ResolveRecordID(records []runtime.Record, target string) (int, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return -1, fmt.Errorf("record id is required")
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].ID == target {
			return i, nil
		}
	}
	var matches []int
	for i, r := range records {
		if strings.HasPrefix(r.ID, target) {
			matches = append(matches, i)
		}
	}
	switch len(matches) {
	case 0:
		return -1, fmt.Errorf("record %q not found", target)
	case 1:
		return matches[0], nil
	default:
		return -1, fmt.Errorf("ambiguous record prefix %q (%d matches)", target, len(matches))
	}
}

// ActivePending scans records and returns the latest unresolved PendingBatch, or nil.
func ActivePending(records []runtime.Record) *runtime.PendingBatch {
	resolved := map[string]bool{}
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		switch r.Kind {
		case runtime.RecordResume:
			if r.ResumeToken != "" {
				resolved[r.ResumeToken] = true
			}
		case runtime.RecordSuspend:
			if r.Pending != nil && r.Pending.Action.Token != "" {
				if resolved[r.Pending.Action.Token] {
					return nil
				}
				cp := *r.Pending
				return &cp
			}
		}
	}
	return nil
}

// HasActiveSuspension reports whether records contain an unresolved PendingBatch.
func HasActiveSuspension(records []runtime.Record) bool {
	return ActivePending(records) != nil
}

// CompactWindowBounds returns the last compact checkpoint index and the KeepFrom
// tail start. lastCompact is -1 when the log has not been compacted.
func CompactWindowBounds(records []runtime.Record) (lastCompact, keepFrom int) {
	lastCompact = -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == runtime.RecordCompact {
			lastCompact = i
			break
		}
	}
	if lastCompact < 0 {
		return -1, 0
	}
	keepFrom = lastCompact + 1
	if id := records[lastCompact].KeepFrom; id != "" {
		for i, r := range records {
			if r.ID == id {
				keepFrom = i
				break
			}
		}
	}
	return lastCompact, keepFrom
}

// ActiveWindowRecords returns the record sequence currently visible to the LLM.
func ActiveWindowRecords(records []runtime.Record) []runtime.Record {
	if len(records) == 0 {
		return nil
	}
	lastCompact, keepFrom := CompactWindowBounds(records)
	if lastCompact < 0 {
		return records
	}
	out := make([]runtime.Record, 0, len(records)-keepFrom+1)
	out = append(out, records[lastCompact])
	for i := keepFrom; i < len(records); i++ {
		if records[i].Kind == runtime.RecordCompact {
			continue
		}
		out = append(out, records[i])
	}
	return out
}

// ProjectRecords projects linear session records into a cache-friendly,
// sanitized Message slice ready for LLM requests.
func ProjectRecords(records []runtime.Record) []runtime.Message {
	if len(records) == 0 {
		return nil
	}

	lastCompact, keepFrom := CompactWindowBounds(records)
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
		if records[i].Kind == runtime.RecordCompact {
			continue
		}
		emit(records[i])
	}
	return sanitizeProjectedMessages(out)
}

func sanitizeProjectedMessages(msgs []runtime.Message) []runtime.Message {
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

func nextRecordSeq(records []runtime.Record) int64 {
	var maxSeq int64
	for _, r := range records {
		if r.Seq > maxSeq {
			maxSeq = r.Seq
		}
	}
	if n := int64(len(records)); n > maxSeq {
		return n + 1
	}
	return maxSeq + 1
}
