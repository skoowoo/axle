package runtime

import (
	"context"
	"fmt"
	"strings"
)

const (
	// DefaultPruneMinChars is the minimum tool output length eligible for L1 pruning.
	DefaultPruneMinChars = 480
	// DefaultPruneSoftRatio triggers L1 zero-cost tool output pruning before L2 LLM compaction.
	DefaultPruneSoftRatio = 0.60
	// maxRecallBytes caps single-record recall output to keep tool responses bounded.
	maxRecallBytes = 24 * 1024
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

// buildRecallTool creates the read-only recall_history tool scoped to a session store,
// letting the agent search or fetch full earlier turns/tool outputs after compaction or pruning.
func (e *Agent) buildRecallTool(store SessionStore, sessionID string) Tool {
	type recallIn struct {
		Query    string `json:"query,omitempty" jsonschema:"Case-insensitive keyword query to search across earlier session turns and tool outputs"`
		RecordID string `json:"record_id,omitempty" jsonschema:"Exact record_id returned by a pruned placeholder or prior recall_history search"`
		Limit    int    `json:"limit,omitempty" jsonschema:"Maximum number of search matches to return (default 8, max 20)"`
	}
	return NewFuncTool(
		"recall_history",
		"Search or read earlier turns and pruned tool outputs from this session's full history log.",
		func(ctx context.Context, in recallIn) (string, error) {
			records, err := store.Load(ctx, sessionID)
			if err != nil {
				return "", err
			}
			eff := EffectiveRecords(records)
			var blobReader BlobReader
			if br, ok := store.(BlobReader); ok {
				blobReader = br
			}

			if id := strings.TrimSpace(in.RecordID); id != "" {
				for _, r := range eff {
					if r.ID == id {
						return formatRecalledRecord(r, blobReader), nil
					}
				}
				return "", fmt.Errorf("record %q not found in session history", id)
			}

			query := strings.TrimSpace(in.Query)
			if query == "" {
				return formatHistoryTimelineIndex(eff), nil
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 8
			}
			if limit > 20 {
				limit = 20
			}
			return searchEffectiveRecords(eff, query, limit, blobReader), nil
		},
		FuncToolReadOnly(),
	)
}

func formatRecalledRecord(r Record, br BlobReader) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[record %s | seq=%d | kind=%s | %s]\n", r.ID, r.Seq, r.Kind, r.CreatedAt.Format("2006-01-02 15:04:05"))
	switch r.Kind {
	case RecordCompact:
		sb.WriteString(r.Summary)
	case RecordMessage:
		if r.Message == nil {
			break
		}
		fmt.Fprintf(&sb, "role: %s\n", r.Message.Role)
		for _, b := range r.Message.Blocks {
			switch b.Type {
			case BlockText:
				if b.Text != "" {
					sb.WriteString(b.Text + "\n")
				}
			case BlockToolCall:
				if b.ToolCall != nil {
					fmt.Fprintf(&sb, "tool_call %s(%s)\n", b.ToolCall.Name, string(b.ToolCall.Input))
				}
			case BlockToolResult:
				if b.ToolResult != nil {
					content := b.ToolResult.TextContent()
					if b.ToolResult.BlobRef != "" && br != nil {
						if full, err := br.ReadBlob(b.ToolResult.BlobRef); err == nil && len(full) > 0 {
							content = string(full)
						}
					}
					if len(content) > maxRecallBytes {
						content = content[:maxRecallBytes] + fmt.Sprintf("\n... [%d bytes truncated]", len(content)-maxRecallBytes)
					}
					fmt.Fprintf(&sb, "tool_result %s:\n%s\n", b.ToolResult.Name, content)
				}
			case BlockImage:
				fmt.Fprintf(&sb, "[image %s blob=%s]\n", b.MimeType, b.BlobRef)
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

func formatHistoryTimelineIndex(eff []Record) string {
	var sb strings.Builder
	sb.WriteString("Session history timeline (pass record_id or query to recall_history):\n")
	count := 0
	for _, r := range eff {
		if r.Kind == RecordCompact && strings.TrimSpace(r.Summary) != "" {
			fmt.Fprintf(&sb, "- %s (seq %d) [checkpoint]: %s\n", r.ID, r.Seq, firstLinePreview(r.Summary, 100))
			count++
			continue
		}
		if r.Kind == RecordMessage && r.Message != nil && r.Message.Role == RoleUser {
			fmt.Fprintf(&sb, "- %s (seq %d) [user]: %s\n", r.ID, r.Seq, firstLinePreview(r.Message.Text(), 100))
			count++
		}
	}
	if count == 0 {
		return "(no earlier history records)"
	}
	return strings.TrimSpace(sb.String())
}

func searchEffectiveRecords(eff []Record, query string, limit int, br BlobReader) string {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return formatHistoryTimelineIndex(eff)
	}
	var matches []string
	for i := len(eff) - 1; i >= 0 && len(matches) < limit; i-- {
		r := eff[i]
		haystack := recordSearchText(r, br)
		if haystack == "" {
			continue
		}
		lower := strings.ToLower(haystack)
		matched := true
		for _, term := range terms {
			if !strings.Contains(lower, term) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		snippet := extractMatchSnippet(haystack, lower, terms[0], 260)
		role := string(r.Kind)
		if r.Message != nil {
			role = string(r.Message.Role)
		}
		matches = append(matches, fmt.Sprintf("- record_id=%s (seq %d, %s): %s", r.ID, r.Seq, role, snippet))
	}
	if len(matches) == 0 {
		return fmt.Sprintf("No history records matched %q.", query)
	}
	return fmt.Sprintf("Found %d matching record(s) (pass record_id to recall_history for full content):\n%s",
		len(matches), strings.Join(matches, "\n"))
}

func recordSearchText(r Record, br BlobReader) string {
	switch r.Kind {
	case RecordCompact:
		return r.Summary
	case RecordMessage:
		if r.Message == nil {
			return ""
		}
		var parts []string
		for _, b := range r.Message.Blocks {
			switch b.Type {
			case BlockText:
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			case BlockToolCall:
				if b.ToolCall != nil {
					parts = append(parts, b.ToolCall.Name+" "+string(b.ToolCall.Input))
				}
			case BlockToolResult:
				if b.ToolResult != nil {
					txt := b.ToolResult.TextContent()
					if b.ToolResult.BlobRef != "" && br != nil && len(txt) < 4096 {
						if full, err := br.ReadBlob(b.ToolResult.BlobRef); err == nil && len(full) > 0 {
							if len(full) > 64*1024 {
								full = full[:64*1024]
							}
							txt = string(full)
						}
					}
					parts = append(parts, b.ToolResult.Name+": "+txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func extractMatchSnippet(orig, lower, term string, maxChars int) string {
	idx := strings.Index(lower, term)
	if idx < 0 {
		return firstLinePreview(orig, maxChars)
	}
	start := max(idx-maxChars/3, 0)
	end := min(start+maxChars, len(orig))
	// Align to valid UTF-8 rune boundaries.
	for start > 0 && (orig[start]&0xc0) == 0x80 {
		start--
	}
	for end < len(orig) && (orig[end]&0xc0) == 0x80 {
		end++
	}
	snippet := strings.Join(strings.Fields(orig[start:end]), " ")
	if start > 0 {
		snippet = "…" + snippet
	}
	if end < len(orig) {
		snippet += "…"
	}
	return snippet
}

func firstLinePreview(s string, maxRunes int) string {
	flat := strings.Join(strings.Fields(s), " ")
	runes := []rune(flat)
	if len(runes) <= maxRunes {
		return flat
	}
	return string(runes[:maxRunes]) + "…"
}
