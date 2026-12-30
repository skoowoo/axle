package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

const (
	// maxRecallBytes caps the target record's recalled output to keep tool responses bounded.
	maxRecallBytes = 24 * 1024
	// maxNeighborBytes caps each surrounding context record around a recalled target.
	maxNeighborBytes = 4 * 1024
	// maxSearchBlobBytes bounds how much of each externalized blob recall_history(query=...) scans.
	maxSearchBlobBytes = 64 * 1024
	// maxSearchTotalBlobBytes bounds total externalized blob bytes read from disk
	// during a single recall_history(query=...) call so long-running sessions stay fast.
	maxSearchTotalBlobBytes = 2 * 1024 * 1024
	// maxTimelineEntries caps the number of recent timeline rows returned by recall_history{}.
	maxTimelineEntries = 60
)

var recallHistorySchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Case-insensitive keyword query to search across earlier session turns and tool outputs"},
    "record_id": {"type": "string", "description": "Exact record_id or unique prefix returned by a prior recall_history search or checkpoint"},
    "surrounding": {"type": "integer", "description": "Number of neighboring message records before and after record_id to include (default 1, max 4; set 0 for only the target record)"},
    "limit": {"type": "integer", "description": "Maximum number of search matches to return (default 8, max 20)"}
  }
}`)

// NewRecallTool creates the read-only recall_history tool scoped to a session store,
// letting the agent search or fetch full earlier turns and tool outputs after compaction.
func NewRecallTool(store runtime.SessionStore, sessionID string) runtime.Tool {
	return &recallTool{store: store, sessionID: sessionID}
}

// NewRecallToolSource returns a runtime.ToolSource that exposes recall_history on demand
// only when the active session has undergone compaction.
func NewRecallToolSource(store runtime.SessionStore) runtime.ToolSource {
	return &recallToolSource{store: store}
}

type recallIn struct {
	Query       string `json:"query,omitempty"`
	RecordID    string `json:"record_id,omitempty"`
	Surrounding *int   `json:"surrounding,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

type recallTool struct {
	store     runtime.SessionStore
	sessionID string
}

type recallToolSource struct {
	store runtime.SessionStore
}

func (s *recallToolSource) Tools(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error) {
	store := sc.Store
	if store == nil {
		store = s.store
	}
	if store == nil || sc.SessionID == "" {
		return nil, nil
	}
	if hc, ok := store.(CompactionChecker); ok {
		has, err := hc.HasCompactedHistory(ctx, sc.SessionID)
		if err != nil || !has {
			return nil, nil
		}
		return []runtime.Tool{NewRecallTool(store, sc.SessionID)}, nil
	}
	recs, err := store.Load(ctx, sc.SessionID)
	if err != nil || !HasCompactedHistory(recs) {
		return nil, nil
	}
	return []runtime.Tool{NewRecallTool(store, sc.SessionID)}, nil
}

func (t *recallTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "recall_history",
		Description: "Search or read earlier turns and tool outputs from this session's full history log.",
		InputSchema: recallHistorySchema,
		ReadOnly:    true,
	}
}

func (t *recallTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in recallIn
	if len(call.Input) > 0 {
		if err := json.Unmarshal(call.Input, &in); err != nil {
			return runtime.ToolResult{ToolCallID: call.ID, Name: "recall_history", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
		}
	}
	out, err := t.run(ctx, in)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "recall_history", Content: err.Error(), IsError: true}, nil
	}
	return runtime.ToolResult{ToolCallID: call.ID, Name: "recall_history", Content: out}, nil
}

func (t *recallTool) run(ctx context.Context, in recallIn) (string, error) {
	var (
		records []runtime.Record
		err     error
	)
	if hr, ok := t.store.(HistoryReader); ok {
		records, err = hr.LoadHistory(ctx, t.sessionID)
	} else {
		records, err = t.store.Load(ctx, t.sessionID)
	}
	if err != nil {
		return "", err
	}
	var blobReader BlobReader
	if br, ok := t.store.(BlobReader); ok {
		blobReader = br
	}

	if id := strings.TrimSpace(in.RecordID); id != "" {
		idx, rerr := runtime.ResolveRecordID(records, id)
		if rerr != nil {
			return "", fmt.Errorf("record %q not found in session history: %w", id, rerr)
		}
		surrounding := 1
		if in.Surrounding != nil {
			surrounding = *in.Surrounding
			if surrounding < 0 {
				surrounding = 0
			}
			if surrounding > 4 {
				surrounding = 4
			}
		}
		return formatRecalledWindow(records, idx, surrounding, blobReader), nil
	}

	query := strings.TrimSpace(in.Query)
	if query == "" {
		return formatHistoryTimelineIndex(records), nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 8
	}
	if limit > 20 {
		limit = 20
	}
	return searchRecords(records, query, limit, blobReader), nil
}

func readBlobBounded(br BlobReader, ref string, maxBytes int) ([]byte, bool, error) {
	if br == nil || ref == "" {
		return nil, false, nil
	}
	if maxBytes > 0 {
		// Read maxBytes+1 so we know whether the underlying blob was truncated.
		data, err := br.ReadBlob(ref, maxBytes+1)
		if err != nil {
			return nil, false, err
		}
		if len(data) > maxBytes {
			return data[:maxBytes], true, nil
		}
		return data, false, nil
	}
	data, err := br.ReadBlob(ref, 0)
	return data, false, err
}

func isDisplayableRecallRecord(r runtime.Record) bool {
	if r.Kind == runtime.RecordMessage && r.Message != nil {
		return true
	}
	return r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != ""
}

func formatRecalledWindow(records []runtime.Record, idx, surrounding int, br BlobReader) string {
	if surrounding <= 0 {
		return formatRecalledRecord(records[idx], br, maxRecallBytes)
	}
	var before []runtime.Record
	for i := idx - 1; i >= 0 && len(before) < surrounding; i-- {
		if isDisplayableRecallRecord(records[i]) {
			before = append(before, records[i])
		}
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}

	var after []runtime.Record
	for i := idx + 1; i < len(records) && len(after) < surrounding; i++ {
		if isDisplayableRecallRecord(records[i]) {
			after = append(after, records[i])
		}
	}
	if len(before) == 0 && len(after) == 0 {
		return formatRecalledRecord(records[idx], br, maxRecallBytes)
	}

	var sections []string
	for _, r := range before {
		sections = append(sections, "[context before]\n"+formatRecalledRecord(r, br, maxNeighborBytes))
	}
	sections = append(sections, ">>> [target record]\n"+formatRecalledRecord(records[idx], br, maxRecallBytes))
	for _, r := range after {
		sections = append(sections, "[context after]\n"+formatRecalledRecord(r, br, maxNeighborBytes))
	}
	return strings.Join(sections, "\n\n---\n\n")
}

func formatRecalledRecord(r runtime.Record, br BlobReader, maxBytes int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[record %s | seq=%d | kind=%s | %s]\n", r.ID, r.Seq, r.Kind, r.CreatedAt.Format("2006-01-02 15:04:05"))
	remaining := maxBytes
	truncated := false
	writeBounded := func(s string) {
		if truncated || s == "" {
			return
		}
		if remaining <= 0 {
			truncated = true
			return
		}
		if len(s) > remaining {
			cut := runtime.AlignUTF8End(s, remaining)
			sb.WriteString(s[:cut])
			fmt.Fprintf(&sb, "\n... [%d+ bytes truncated]", len(s)-cut)
			remaining = 0
			truncated = true
			return
		}
		sb.WriteString(s)
		remaining -= len(s)
	}

	switch r.Kind {
	case runtime.RecordCompact:
		writeBounded(r.Summary)
	case runtime.RecordMessage:
		if r.Message == nil {
			break
		}
		fmt.Fprintf(&sb, "role: %s\n", r.Message.Role)
		for _, b := range r.Message.Blocks {
			if truncated {
				break
			}
			switch b.Type {
			case runtime.BlockText:
				if b.Text != "" {
					writeBounded(b.Text)
					writeBounded("\n")
				}
			case runtime.BlockToolCall:
				if b.ToolCall != nil {
					writeBounded("tool_call ")
					writeBounded(b.ToolCall.Name)
					writeBounded("(")
					writeBounded(string(b.ToolCall.Input))
					writeBounded(")\n")
				}
			case runtime.BlockToolResult:
				if b.ToolResult != nil {
					writeBounded("tool_result ")
					writeBounded(b.ToolResult.Name)
					writeBounded(":\n")
					if truncated {
						break
					}
					content := b.ToolResult.TextContent()
					blobTruncated := false
					if b.ToolResult.BlobRef != "" && br != nil {
						if data, more, err := readBlobBounded(br, b.ToolResult.BlobRef, remaining+4); err == nil && len(data) > 0 {
							content = string(data)
							blobTruncated = more
						}
					}
					writeBounded(content)
					if blobTruncated && !truncated {
						sb.WriteString("\n... [blob truncated]")
						remaining = 0
						truncated = true
					} else {
						writeBounded("\n")
					}
				}
			case runtime.BlockImage:
				writeBounded(fmt.Sprintf("[image %s blob=%s]\n", b.MimeType, b.BlobRef))
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

func checkpointPreview(summary string, maxRunes int) string {
	for _, line := range strings.Split(summary, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		trimmed = strings.TrimSpace(strings.TrimLeft(trimmed, "-*•"))
		if trimmed != "" {
			return firstLinePreview(trimmed, maxRunes)
		}
	}
	return firstLinePreview(summary, maxRunes)
}

func formatHistoryTimelineIndex(eff []runtime.Record) string {
	var rows []string
	for _, r := range eff {
		if r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != "" {
			rows = append(rows, fmt.Sprintf("- %s (seq %d) [checkpoint]: %s", r.ID, r.Seq, checkpointPreview(r.Summary, 100)))
			continue
		}
		if r.Kind == runtime.RecordMessage && r.Message != nil && r.Message.Role == runtime.RoleUser {
			rows = append(rows, fmt.Sprintf("- %s (seq %d) [user]: %s", r.ID, r.Seq, firstLinePreview(r.Message.Text(), 100)))
		}
	}
	if len(rows) == 0 {
		return "(no earlier history records)"
	}
	var sb strings.Builder
	if len(rows) > maxTimelineEntries {
		fmt.Fprintf(&sb, "Session history timeline (showing latest %d of %d entries; pass query to search older history, or record_id to read):\n", maxTimelineEntries, len(rows))
		rows = rows[len(rows)-maxTimelineEntries:]
	} else {
		sb.WriteString("Session history timeline (pass record_id or query to recall_history):\n")
	}
	sb.WriteString(strings.Join(rows, "\n"))
	return strings.TrimSpace(sb.String())
}

func searchRecords(records []runtime.Record, query string, limit int, br BlobReader) string {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return formatHistoryTimelineIndex(records)
	}
	blobBudget := maxSearchTotalBlobBytes
	var matches []string
	for i := len(records) - 1; i >= 0 && len(matches) < limit; i-- {
		r := records[i]
		haystack := recordSearchText(r, br, &blobBudget)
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

func needsBlobSearchRead(tr *runtime.ToolResult, txt string) bool {
	if tr == nil || tr.BlobRef == "" {
		return false
	}
	if tr.ByteCount > 0 {
		return tr.ByteCount > len(txt)
	}
	return len(txt) < 4096
}

func recordSearchText(r runtime.Record, br BlobReader, blobBudget *int) string {
	switch r.Kind {
	case runtime.RecordCompact:
		return r.Summary
	case runtime.RecordMessage:
		if r.Message == nil {
			return ""
		}
		var parts []string
		for _, b := range r.Message.Blocks {
			switch b.Type {
			case runtime.BlockText:
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			case runtime.BlockToolCall:
				if b.ToolCall != nil {
					parts = append(parts, b.ToolCall.Name+" "+string(b.ToolCall.Input))
				}
			case runtime.BlockToolResult:
				if b.ToolResult != nil {
					txt := b.ToolResult.TextContent()
					if br != nil && needsBlobSearchRead(b.ToolResult, txt) {
						readCap := maxSearchBlobBytes
						if blobBudget != nil {
							if *blobBudget <= 0 {
								readCap = 0
							} else if *blobBudget < readCap {
								readCap = *blobBudget
							}
						}
						if readCap > 0 {
							if data, _, err := readBlobBounded(br, b.ToolResult.BlobRef, readCap); err == nil && len(data) > 0 {
								if blobBudget != nil {
									*blobBudget -= len(data)
								}
								s := string(data)
								s = s[:runtime.AlignUTF8End(s, len(s))]
								txt = s
							}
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
	if idx < 0 || len(orig) == 0 {
		return firstLinePreview(orig, maxChars)
	}
	if idx > len(orig) {
		idx = len(orig)
	}
	start := runtime.AlignUTF8End(orig, max(idx-maxChars/3, 0))
	end := runtime.AlignUTF8Start(orig, min(start+maxChars, len(orig)))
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
