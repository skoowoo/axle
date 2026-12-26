package runtime

import (
	"fmt"
	"strings"
)

const (
	// DefaultPruneMinChars is the minimum tool output length eligible for L1 pruning.
	DefaultPruneMinChars = 480
	// DefaultPruneSoftRatio triggers L1 zero-cost tool output pruning before L2 LLM compaction.
	DefaultPruneSoftRatio = 0.60
	// DefaultPruneMaxTokens caps the L1 pruning threshold so ultra-large context windows
	// (e.g. 1M tokens) still prune stale large tool outputs instead of accumulating hundreds of thousands of tokens.
	DefaultPruneMaxTokens = 128_000
)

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

// ActiveWindowRecords returns the record sequence currently visible to the LLM:
// if a RecordCompact exists, it returns [lastCompact] followed by its preserved KeepFrom tail
// and all subsequent records (in chronological order), excluding already-compacted older records.
func ActiveWindowRecords(records []Record) []Record {
	if len(records) == 0 {
		return nil
	}
	lastCompact := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordCompact {
			lastCompact = i
			break
		}
	}
	if lastCompact < 0 {
		return records
	}
	keepFrom := lastCompact + 1
	if id := records[lastCompact].KeepFrom; id != "" {
		for i, r := range records {
			if r.ID == id {
				keepFrom = i
				break
			}
		}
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

// HasCompactedOrPrunedHistory reports whether the session log has undergone L1 pruning
// or L2 compaction, meaning earlier turns are compressed and recall_history is useful.
func HasCompactedOrPrunedHistory(records []Record) bool {
	for _, r := range records {
		if (r.Kind == RecordCompact && strings.TrimSpace(r.Summary) != "") ||
			(r.Kind == RecordPrune && strings.TrimSpace(r.PruneUpTo) != "") {
			return true
		}
	}
	return false
}

// projectRecords applies the L2 compaction boundary and L1 pruning watermark
// to turn linear session records into a cache-friendly Message slice for LLM requests.
func projectRecords(records []Record) []Message {
	if len(records) == 0 {
		return nil
	}

	lastCompact := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordCompact {
			lastCompact = i
			break
		}
	}

	// Find latest L1 prune watermark position (record index <= pruneIdx will have large tool outputs folded).
	pruneIdx := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordPrune && strings.TrimSpace(records[i].PruneUpTo) != "" {
			target := records[i].PruneUpTo
			for j := i - 1; j >= 0; j-- {
				if records[j].ID == target {
					pruneIdx = j
					break
				}
			}
			break
		}
	}

	var out []Message
	emit := func(idx int, r Record) {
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
			msg := *r.Message
			if pruneIdx >= 0 && idx <= pruneIdx && msg.Role == RoleTool {
				msg = pruneToolMessage(r.ID, msg)
			}
			out = append(out, msg)
		}
	}

	if lastCompact < 0 {
		for i, r := range records {
			emit(i, r)
		}
		return sanitizeHistory(out)
	}

	emit(lastCompact, records[lastCompact])
	keepFrom := lastCompact + 1
	if id := records[lastCompact].KeepFrom; id != "" {
		for i, r := range records {
			if r.ID == id {
				keepFrom = i
				break
			}
		}
	}
	for i := keepFrom; i < len(records); i++ {
		if i == lastCompact {
			continue
		}
		emit(i, records[i])
	}
	return sanitizeHistory(out)
}

func pruneToolMessage(recID string, msg Message) Message {
	changed := false
	blocks := make([]ContentBlock, len(msg.Blocks))
	for i, b := range msg.Blocks {
		if b.Type == BlockToolResult && b.ToolResult != nil {
			tr := *b.ToolResult
			textLen := len(tr.TextContent())
			byteCount := tr.ByteCount
			if byteCount == 0 {
				byteCount = textLen
			}
			if textLen >= DefaultPruneMinChars || tr.HasImages() {
				changed = true
				name := tr.Name
				if name == "" {
					name = "tool"
				}
				tr.Content = fmt.Sprintf("[pruned tool output: %s (%d bytes); use recall_history with record_id=%q if full output is needed]", name, byteCount, recID)
				tr.Blocks = nil
				b.ToolResult = &tr
			}
		}
		blocks[i] = b
	}
	if !changed {
		return msg
	}
	msg.Blocks = blocks
	return msg
}
