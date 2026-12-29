package runtime

import (
	"fmt"
	"strings"
)

const (
	// DefaultOutputReserveTokens is the default output headroom subtracted from ContextWindow
	// when computing effective compaction thresholds if MaxTokens is unset.
	DefaultOutputReserveTokens = 16_384
	// DefaultAsyncCompactSoftRatio triggers optional post-run background pre-compaction
	// when estimated tokens reach this fraction of the effective context window.
	DefaultAsyncCompactSoftRatio = 0.65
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

func activeWindowBounds(records []Record) (lastCompact, keepFrom int) {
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
	lastCompact, keepFrom := activeWindowBounds(records)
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

// HasCompactedHistory reports whether the session log has undergone compaction,
// meaning earlier turns are archived and recall_history is useful.
func HasCompactedHistory(records []Record) bool {
	for _, r := range records {
		if r.Kind == RecordCompact && strings.TrimSpace(r.Summary) != "" {
			return true
		}
	}
	return false
}

// projectRecords applies the latest compaction boundary to turn linear session
// records into an immutable, cache-friendly Message slice for LLM requests.
func projectRecords(records []Record) []Message {
	if len(records) == 0 {
		return nil
	}

	lastCompact, keepFrom := activeWindowBounds(records)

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
	return sanitizeHistory(out)
}
