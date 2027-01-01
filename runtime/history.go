package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// --- Record Log Helpers ---

// AppendRecord assigns the next monotonic sequence number (when rec.Seq <= 0),
// appends rec to store, and returns the updated records slice.
func AppendRecord(ctx context.Context, store SessionStore, sessionID string, records []Record, rec Record) ([]Record, error) {
	if rec.Seq <= 0 {
		rec.Seq = nextRecordSeq(records)
	}
	if err := store.Append(ctx, sessionID, rec); err != nil {
		return records, err
	}
	return append(records, rec), nil
}

func newResumeRecord(token string, meta map[string]any) Record {
	return Record{
		ID:          uuid.NewString(),
		Kind:        RecordResume,
		ResumeToken: token,
		CreatedAt:   time.Now(),
		Meta:        meta,
	}
}

func newToolResultRecord(blocks []ContentBlock) Record {
	now := time.Now()
	msg := Message{
		ID:        uuid.NewString(),
		Role:      RoleTool,
		Blocks:    blocks,
		CreatedAt: now,
	}
	return Record{
		ID:        uuid.NewString(),
		Kind:      RecordMessage,
		Message:   &msg,
		CreatedAt: now,
	}
}

// ResolveRecordID matches an exact record ID or unique ID prefix against records.
func ResolveRecordID(records []Record, target string) (int, error) {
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

// CompactWindowBounds returns the last compact checkpoint index and the KeepFrom
// tail start. lastCompact is -1 when the log has not been compacted.
// A missing KeepFrom ID falls back to lastCompact+1, matching the compaction engine.
func CompactWindowBounds(records []Record) (lastCompact, keepFrom int) {
	lastCompact = -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordCompact {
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

// ActiveWindowRecords returns the record sequence currently visible to the LLM:
// if a RecordCompact exists, it returns [lastCompact] followed by its preserved KeepFrom tail
// and all subsequent records (in chronological order), excluding already-compacted older records.
func ActiveWindowRecords(records []Record) []Record {
	if len(records) == 0 {
		return nil
	}
	lastCompact, keepFrom := CompactWindowBounds(records)
	if lastCompact < 0 {
		return records
	}
	out := make([]Record, 0, len(records)-keepFrom+1)
	out = append(out, records[lastCompact])
	for i := keepFrom; i < len(records); i++ {
		if i == lastCompact {
			continue
		}
		out = append(out, records[i])
	}
	return out
}

// ProjectRecords projects linear session records into a cache-friendly,
// sanitized Message slice ready for LLM requests.
func ProjectRecords(records []Record) []Message {
	if len(records) == 0 {
		return nil
	}

	lastCompact, keepFrom := CompactWindowBounds(records)

	var out []Message
	emit := func(r Record) {
		switch r.Kind {
		case RecordCompact:
			if strings.TrimSpace(r.Summary) != "" {
				out = append(out, Message{
					Role:      RoleUser,
					Blocks:    []ContentBlock{TextBlock("[Conversation checkpoint]\n" + r.Summary)},
					CreatedAt: r.CreatedAt,
				})
			}
		case RecordMessage:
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
	return sanitizeProjectedMessages(out)
}

func sanitizeProjectedMessages(msgs []Message) []Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == RoleTool {
			continue
		}
		out = append(out, m)
		if m.Role != RoleAssistant {
			continue
		}
		calls := m.ToolCalls()
		if len(calls) == 0 {
			continue
		}
		expected := make(map[string]ToolCall, len(calls))
		for _, c := range calls {
			expected[c.ID] = c
		}
		seen := make(map[string]bool, len(calls))
		var toolBlocks []ContentBlock
		for i+1 < len(msgs) && msgs[i+1].Role == RoleTool {
			i++
			for _, b := range msgs[i].Blocks {
				if b.Type == BlockToolResult && b.ToolResult != nil {
					if _, ok := expected[b.ToolResult.ToolCallID]; ok && !seen[b.ToolResult.ToolCallID] {
						seen[b.ToolResult.ToolCallID] = true
						toolBlocks = append(toolBlocks, b)
					}
				}
			}
		}
		for _, c := range calls {
			if !seen[c.ID] {
				tr := ToolResult{
					ToolCallID: c.ID,
					Name:       c.Name,
					Content:    "[tool execution interrupted]",
					IsError:    true,
				}
				toolBlocks = append(toolBlocks, ContentBlock{Type: BlockToolResult, ToolResult: &tr})
			}
		}
		if len(toolBlocks) > 0 {
			out = append(out, Message{
				Role:      RoleTool,
				Blocks:    toolBlocks,
				CreatedAt: m.CreatedAt,
			})
		}
	}
	return out
}

func nextRecordSeq(records []Record) int64 {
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
