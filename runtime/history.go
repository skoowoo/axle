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
)

// EffectiveRecords resolves append-only RecordRewind entries in a linear session log
// and returns the active logical record sequence.
func EffectiveRecords(records []Record) []Record {
	if len(records) == 0 {
		return nil
	}
	out := make([]Record, 0, len(records))
	for _, r := range records {
		if r.Kind != RecordRewind {
			out = append(out, r)
			continue
		}
		target := strings.TrimSpace(r.RewindTo)
		if target == "" {
			// Rewind all messages/checkpoints while retaining initial meta header if present.
			var kept []Record
			for _, prev := range out {
				if prev.Kind == RecordMeta {
					kept = append(kept, prev)
				}
			}
			out = kept
			continue
		}
		idx := -1
		for i := len(out) - 1; i >= 0; i-- {
			if out[i].ID == target {
				idx = i
				break
			}
		}
		if idx >= 0 {
			out = out[:idx+1]
		}
	}
	return out
}

// ResolveRecordID matches an exact record ID or unique ID prefix against eff.
func ResolveRecordID(eff []Record, target string) (int, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return -1, fmt.Errorf("record id is required")
	}
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].ID == target {
			return i, nil
		}
	}
	var matches []int
	for i, r := range eff {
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

// ActiveWindowRecords returns the logical record sequence currently visible to the LLM:
// if a RecordCompact exists, it returns [lastCompact] followed by its preserved KeepFrom tail
// and all subsequent records (in chronological order), excluding already-compacted older records.
func ActiveWindowRecords(records []Record) []Record {
	eff := EffectiveRecords(records)
	if len(eff) == 0 {
		return nil
	}
	lastCompact := -1
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].Kind == RecordCompact {
			lastCompact = i
			break
		}
	}
	if lastCompact < 0 {
		return eff
	}
	keepFrom := lastCompact + 1
	if id := eff[lastCompact].KeepFrom; id != "" {
		for i, r := range eff {
			if r.ID == id {
				keepFrom = i
				break
			}
		}
	}
	out := make([]Record, 0, len(eff)-keepFrom+1)
	out = append(out, eff[lastCompact])
	for i := keepFrom; i < len(eff); i++ {
		if i == lastCompact {
			continue
		}
		out = append(out, eff[i])
	}
	return out
}

// HasCompactedOrPrunedHistory reports whether the session log has undergone L1 pruning
// or L2 compaction, meaning earlier turns are compressed and recall_history is useful.
func HasCompactedOrPrunedHistory(records []Record) bool {
	eff := EffectiveRecords(records)
	for _, r := range eff {
		if (r.Kind == RecordCompact && strings.TrimSpace(r.Summary) != "") ||
			(r.Kind == RecordPrune && strings.TrimSpace(r.PruneUpTo) != "") {
			return true
		}
	}
	return false
}

// projectRecords applies EffectiveRecords, L2 compaction boundary, and L1 pruning watermark
// to turn raw session records into a cache-friendly Message slice for LLM requests.
func projectRecords(records []Record) []Message {
	eff := EffectiveRecords(records)
	if len(eff) == 0 {
		return nil
	}

	lastCompact := -1
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].Kind == RecordCompact {
			lastCompact = i
			break
		}
	}

	// Find latest L1 prune watermark position (record index <= pruneIdx will have large tool outputs folded).
	pruneIdx := -1
	for i := len(eff) - 1; i >= 0; i-- {
		if eff[i].Kind == RecordPrune && strings.TrimSpace(eff[i].PruneUpTo) != "" {
			target := eff[i].PruneUpTo
			for j := i - 1; j >= 0; j-- {
				if eff[j].ID == target {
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
		for i, r := range eff {
			emit(i, r)
		}
		return sanitizeHistory(out)
	}

	emit(lastCompact, eff[lastCompact])
	keepFrom := lastCompact + 1
	if id := eff[lastCompact].KeepFrom; id != "" {
		for i, r := range eff {
			if r.ID == id {
				keepFrom = i
				break
			}
		}
	}
	for i := keepFrom; i < len(eff); i++ {
		if i == lastCompact {
			continue
		}
		emit(i, eff[i])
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
