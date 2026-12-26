package session

import (
	"context"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

// maxRecallBytes caps single-record recall output to keep tool responses bounded.
const maxRecallBytes = 24 * 1024

// NewRecallTool creates the read-only recall_history tool scoped to a session store,
// letting the agent search or fetch full earlier turns/tool outputs after compaction or pruning.
func NewRecallTool(store runtime.SessionStore, sessionID string) runtime.Tool {
	type recallIn struct {
		Query    string `json:"query,omitempty" jsonschema:"Case-insensitive keyword query to search across earlier session turns and tool outputs"`
		RecordID string `json:"record_id,omitempty" jsonschema:"Exact record_id returned by a pruned placeholder or prior recall_history search"`
		Limit    int    `json:"limit,omitempty" jsonschema:"Maximum number of search matches to return (default 8, max 20)"`
	}
	return tool.NewFuncTool(
		"recall_history",
		"Search or read earlier turns and pruned tool outputs from this session's full history log.",
		func(ctx context.Context, in recallIn) (string, error) {
			records, err := store.Load(ctx, sessionID)
			if err != nil {
				return "", err
			}
			var blobReader runtime.BlobReader
			if br, ok := store.(runtime.BlobReader); ok {
				blobReader = br
			}

			if id := strings.TrimSpace(in.RecordID); id != "" {
				idx, rerr := runtime.ResolveRecordID(records, id)
				if rerr != nil {
					return "", fmt.Errorf("record %q not found in session history: %w", id, rerr)
				}
				return formatRecalledRecord(records[idx], blobReader), nil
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
		},
		tool.FuncToolReadOnly(),
	)
}

// NewRecallToolSource returns a runtime.ToolSource that exposes recall_history on demand
// only when the active session has undergone L1 pruning or L2 compaction.
func NewRecallToolSource(store runtime.SessionStore) runtime.ToolSource {
	return &recallToolSource{store: store}
}

type recallToolSource struct {
	store runtime.SessionStore
}

func (s *recallToolSource) Tools(ctx context.Context, _ int, meta map[string]any) ([]runtime.Tool, error) {
	if s.store == nil || meta == nil {
		return nil, nil
	}
	sid, _ := meta[runtime.MetaKeySessionID].(string)
	if sid == "" {
		return nil, nil
	}
	if has, ok := meta[runtime.MetaKeyHasCompactedHistory].(bool); ok {
		if !has {
			return nil, nil
		}
		return []runtime.Tool{NewRecallTool(s.store, sid)}, nil
	}
	recs, err := s.store.Load(ctx, sid)
	if err != nil || !runtime.HasCompactedOrPrunedHistory(recs) {
		return nil, nil
	}
	return []runtime.Tool{NewRecallTool(s.store, sid)}, nil
}

func formatRecalledRecord(r runtime.Record, br runtime.BlobReader) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[record %s | seq=%d | kind=%s | %s]\n", r.ID, r.Seq, r.Kind, r.CreatedAt.Format("2006-01-02 15:04:05"))
	switch r.Kind {
	case runtime.RecordCompact:
		sb.WriteString(r.Summary)
	case runtime.RecordMessage:
		if r.Message == nil {
			break
		}
		fmt.Fprintf(&sb, "role: %s\n", r.Message.Role)
		for _, b := range r.Message.Blocks {
			switch b.Type {
			case runtime.BlockText:
				if b.Text != "" {
					sb.WriteString(b.Text + "\n")
				}
			case runtime.BlockToolCall:
				if b.ToolCall != nil {
					fmt.Fprintf(&sb, "tool_call %s(%s)\n", b.ToolCall.Name, string(b.ToolCall.Input))
				}
			case runtime.BlockToolResult:
				if b.ToolResult != nil {
					content := b.ToolResult.TextContent()
					if b.ToolResult.BlobRef != "" && br != nil {
						if full, err := br.ReadBlob(b.ToolResult.BlobRef); err == nil && len(full) > 0 {
							content = string(full)
						}
					}
					if len(content) > maxRecallBytes {
						cut := alignUTF8End(content, maxRecallBytes)
						content = content[:cut] + fmt.Sprintf("\n... [%d bytes truncated]", len(content)-cut)
					}
					fmt.Fprintf(&sb, "tool_result %s:\n%s\n", b.ToolResult.Name, content)
				}
			case runtime.BlockImage:
				fmt.Fprintf(&sb, "[image %s blob=%s]\n", b.MimeType, b.BlobRef)
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

func formatHistoryTimelineIndex(eff []runtime.Record) string {
	var sb strings.Builder
	sb.WriteString("Session history timeline (pass record_id or query to recall_history):\n")
	count := 0
	for _, r := range eff {
		if r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != "" {
			fmt.Fprintf(&sb, "- %s (seq %d) [checkpoint]: %s\n", r.ID, r.Seq, firstLinePreview(r.Summary, 100))
			count++
			continue
		}
		if r.Kind == runtime.RecordMessage && r.Message != nil && r.Message.Role == runtime.RoleUser {
			fmt.Fprintf(&sb, "- %s (seq %d) [user]: %s\n", r.ID, r.Seq, firstLinePreview(r.Message.Text(), 100))
			count++
		}
	}
	if count == 0 {
		return "(no earlier history records)"
	}
	return strings.TrimSpace(sb.String())
}

func searchRecords(records []runtime.Record, query string, limit int, br runtime.BlobReader) string {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return formatHistoryTimelineIndex(records)
	}
	var matches []string
	for i := len(records) - 1; i >= 0 && len(matches) < limit; i-- {
		r := records[i]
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

func recordSearchText(r runtime.Record, br runtime.BlobReader) string {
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
					if b.ToolResult.BlobRef != "" && br != nil && len(txt) < 4096 {
						if full, err := br.ReadBlob(b.ToolResult.BlobRef); err == nil && len(full) > 0 {
							s := string(full)
							if len(s) > 64*1024 {
								s = s[:alignUTF8End(s, 64*1024)]
							}
							txt = s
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
	start := max(idx-maxChars/3, 0)
	end := min(start+maxChars, len(orig))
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
