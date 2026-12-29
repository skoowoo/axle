package tool

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/skoowoo/axle/runtime"
)

const (
	// maxRecallBytes caps the target record's recalled output to keep tool responses bounded.
	maxRecallBytes = 24 * 1024
	// maxNeighborBytes caps each surrounding context record around a recalled target.
	maxNeighborBytes = 4 * 1024
)

// NewRecallTool creates the read-only recall_history tool scoped to a session store,
// letting the agent search or fetch full earlier turns and tool outputs after compaction.
func NewRecallTool(store runtime.SessionStore, sessionID string) runtime.Tool {
	type recallIn struct {
		Query       string `json:"query,omitempty" jsonschema:"Case-insensitive keyword query to search across earlier session turns and tool outputs"`
		RecordID    string `json:"record_id,omitempty" jsonschema:"Exact record_id or unique prefix returned by a prior recall_history search or checkpoint"`
		Surrounding *int   `json:"surrounding,omitempty" jsonschema:"Number of neighboring message records before and after record_id to include (default 1, max 4; set 0 for only the target record)"`
		Limit       int    `json:"limit,omitempty" jsonschema:"Maximum number of search matches to return (default 8, max 20)"`
	}
	return NewFunc(
		"recall_history",
		"Search or read earlier turns and tool outputs from this session's full history log.",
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
		},
		WithReadOnly(),
	)
}

// NewRecallToolSource returns a runtime.ToolSource that exposes recall_history on demand
// only when the active session has undergone compaction.
func NewRecallToolSource(store runtime.SessionStore) runtime.ToolSource {
	return &recallToolSource{store: store}
}

type recallToolSource struct {
	store runtime.SessionStore
}

func (s *recallToolSource) Tools(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error) {
	if s.store == nil || sc.SessionID == "" {
		return nil, nil
	}
	if sc.HasCompactedHistory {
		return []runtime.Tool{NewRecallTool(s.store, sc.SessionID)}, nil
	}
	if sc.Step > 0 {
		// Inside the runtime loop, ToolSourceState.HasCompactedHistory is precomputed once per step.
		return nil, nil
	}
	recs, err := s.store.Load(ctx, sc.SessionID)
	if err != nil || !runtime.HasCompactedHistory(recs) {
		return nil, nil
	}
	return []runtime.Tool{NewRecallTool(s.store, sc.SessionID)}, nil
}

// NewRecallCueReminder returns a zero-cost RunReminder that scans archived
// in-memory session records (including inline tool-result previews) for
// distinctive lexical matches against the current user prompt. It never reads
// externalized blob files from disk, and emits concise ephemeral tail cues
// pointing to recall_history without modifying StaticPrefix or cached history.
func NewRecallCueReminder() runtime.RunReminder {
	return runtime.RunReminderFunc(func(_ context.Context, state runtime.RunState) (string, error) {
		if !runtime.HasCompactedHistory(state.Records) {
			return "", nil
		}
		var inputParts []string
		for _, b := range state.Input {
			if b.Type == runtime.BlockText && strings.TrimSpace(b.Text) != "" {
				inputParts = append(inputParts, b.Text)
			}
		}
		if len(inputParts) == 0 {
			return "", nil
		}
		tokens := extractCueTokens(strings.Join(inputParts, "\n"))
		if len(tokens) == 0 {
			return "", nil
		}
		archived := archivedRecords(state.Records)
		if len(archived) == 0 {
			return "", nil
		}
		return buildRecallCueHint(archived, tokens), nil
	})
}

func isDisplayableRecallRecord(r runtime.Record) bool {
	if r.Kind == runtime.RecordMessage && r.Message != nil {
		return true
	}
	return r.Kind == runtime.RecordCompact && strings.TrimSpace(r.Summary) != ""
}

func formatRecalledWindow(records []runtime.Record, idx, surrounding int, br runtime.BlobReader) string {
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

func formatRecalledRecord(r runtime.Record, br runtime.BlobReader, maxBytes int) string {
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
					writeBounded(b.Text + "\n")
				}
			case runtime.BlockToolCall:
				if b.ToolCall != nil {
					writeBounded(fmt.Sprintf("tool_call %s(%s)\n", b.ToolCall.Name, string(b.ToolCall.Input)))
				}
			case runtime.BlockToolResult:
				if b.ToolResult != nil {
					content := b.ToolResult.TextContent()
					if b.ToolResult.BlobRef != "" && br != nil {
						if full, err := br.ReadBlob(b.ToolResult.BlobRef); err == nil && len(full) > 0 {
							content = string(full)
						}
					}
					writeBounded(fmt.Sprintf("tool_result %s:\n%s\n", b.ToolResult.Name, content))
				}
			case runtime.BlockImage:
				writeBounded(fmt.Sprintf("[image %s blob=%s]\n", b.MimeType, b.BlobRef))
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

// archivedRecords returns original message records that are no longer
// verbatim in the active LLM window (earlier turns folded by compaction).
func archivedRecords(records []runtime.Record) []runtime.Record {
	lastCompact := -1
	keepFrom := 0
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == runtime.RecordCompact {
			lastCompact = i
			keepFrom = i + 1
			if id := records[i].KeepFrom; id != "" {
				for j, r := range records {
					if r.ID == id {
						keepFrom = j
						break
					}
				}
			}
			break
		}
	}
	if lastCompact < 0 {
		return nil
	}
	var out []runtime.Record
	for i, r := range records {
		if i >= keepFrom {
			break
		}
		if i == lastCompact || r.Kind != runtime.RecordMessage || r.Message == nil {
			continue
		}
		out = append(out, r)
	}
	return out
}

type cueToken struct {
	raw    string
	lower  string
	weight int
}

var cueStopwords = map[string]struct{}{
	"this": {}, "that": {}, "with": {}, "from": {}, "have": {}, "will": {},
	"what": {}, "when": {}, "where": {}, "which": {}, "about": {}, "into": {},
	"your": {}, "they": {}, "them": {}, "then": {}, "than": {}, "there": {},
	"their": {}, "would": {}, "could": {}, "should": {}, "please": {}, "thanks": {},
	"thank": {}, "just": {}, "like": {}, "make": {}, "some": {}, "more": {},
	"also": {}, "only": {}, "very": {}, "need": {}, "want": {}, "does": {},
	"were": {}, "been": {}, "being": {}, "here": {}, "continue": {}, "check": {},
	"update": {}, "change": {}, "using": {}, "after": {}, "before": {},
}

func extractCueTokens(text string) []cueToken {
	seen := map[string]struct{}{}
	var tokens []cueToken
	add := func(raw string, weight int) {
		raw = strings.Trim(raw, `"'()[]{}<>,;:!?*`)
		lower := strings.ToLower(raw)
		if lower == "" {
			return
		}
		if _, dup := seen[lower]; dup {
			return
		}
		seen[lower] = struct{}{}
		tokens = append(tokens, cueToken{raw: raw, lower: lower, weight: weight})
	}

	for _, field := range strings.Fields(text) {
		if len(tokens) >= 24 {
			break
		}
		cleaned := strings.Trim(field, `"'()[]{}<>,;:!?*`)
		if cleaned == "" {
			continue
		}
		if hasCJK(cleaned) {
			for _, seg := range splitCJKSegments(cleaned) {
				if len(tokens) >= 24 {
					break
				}
				if len([]rune(seg)) >= 2 {
					add(seg, 2)
				}
			}
			continue
		}
		if isHighSignalIdentifier(cleaned) {
			add(cleaned, 3)
			continue
		}
		lower := strings.ToLower(cleaned)
		if len(lower) >= 4 {
			if _, stop := cueStopwords[lower]; !stop {
				add(cleaned, 1)
			}
		}
	}
	return tokens
}

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func isCJKFunctionalSeparator(r rune) bool {
	switch r {
	case '的', '了', '在', '是', '和', '与', '把', '被', '给', '对', '从', '到',
		'吗', '呢', '吧', '啊', '这', '那', '里', '中', '上', '下', '有', '不',
		'要', '请', '帮', '我', '你', '它', '们', '就', '再', '还', '也', '都',
		'，', '。', '？', '！', '、', '：', '；', '（', '）', '「', '」', '“', '”':
		return true
	}
	return !unicode.Is(unicode.Han, r) && !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '.' && r != '/'
}

func splitCJKSegments(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) >= 2 {
			out = append(out, string(cur))
		}
		cur = cur[:0]
	}
	for _, r := range s {
		if isCJKFunctionalSeparator(r) {
			flush()
			continue
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

func isHighSignalIdentifier(s string) bool {
	if len(s) < 3 {
		return false
	}
	hasUpper, hasLower, hasDigit := false, false, false
	for i, r := range s {
		switch {
		case r == '/' || r == '_' || r == ':' || r == '#':
			return true
		case r == '.' && i > 0 && i < len(s)-1:
			return true
		case r == '-' && i > 0 && i < len(s)-1:
			return true
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsDigit(r):
			hasDigit = true
		}
	}
	if hasDigit && (hasUpper || hasLower || len(s) >= 3) {
		return true
	}
	// camelCase / PascalCase (internal uppercase) or ALL_CAPS >= 3
	if hasUpper && !hasLower && len(s) >= 3 {
		return true
	}
	if hasUpper && hasLower {
		for i, r := range s {
			if i > 0 && unicode.IsUpper(r) {
				return true
			}
		}
	}
	return false
}

func buildRecallCueHint(archived []runtime.Record, tokens []cueToken) string {
	type doc struct {
		rec      runtime.Record
		haystack string
		lower    string
	}
	docs := make([]doc, 0, len(archived))
	df := make([]int, len(tokens))
	for _, r := range archived {
		h := recordSearchText(r, nil)
		if h == "" {
			continue
		}
		l := strings.ToLower(h)
		docs = append(docs, doc{rec: r, haystack: h, lower: l})
		for ti, tok := range tokens {
			if strings.Contains(l, tok.lower) {
				df[ti]++
			}
		}
	}
	if len(docs) == 0 {
		return ""
	}

	type scoredMatch struct {
		doc      doc
		score    int
		bestTerm string
	}
	var matches []scoredMatch
	for _, d := range docs {
		score := 0
		bestWeight := -1
		bestTerm := ""
		for ti, tok := range tokens {
			if df[ti] == 0 {
				continue
			}
			// Ignore overly common terms when enough archived records exist.
			if len(docs) >= 4 && df[ti]*10 > len(docs)*6 {
				continue
			}
			if !strings.Contains(d.lower, tok.lower) {
				continue
			}
			rarity := 1
			if df[ti] <= 2 {
				rarity = 2
			}
			pts := tok.weight * rarity
			score += pts
			if pts > bestWeight {
				bestWeight = pts
				bestTerm = tok.lower
			}
		}
		if score >= 4 && bestTerm != "" {
			matches = append(matches, scoredMatch{doc: d, score: score, bestTerm: bestTerm})
		}
	}
	if len(matches) == 0 {
		return ""
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].doc.rec.Seq > matches[j].doc.rec.Seq
	})
	const maxCues = 3
	if len(matches) > maxCues {
		matches = matches[:maxCues]
	}

	var sb strings.Builder
	sb.WriteString("Archived history cues matching your current prompt (call recall_history with record_id to inspect full context):")
	for _, m := range matches {
		snippet := extractMatchSnippet(m.doc.haystack, m.doc.lower, m.bestTerm, 180)
		role := string(m.doc.rec.Kind)
		if m.doc.rec.Message != nil {
			role = string(m.doc.rec.Message.Role)
		}
		fmt.Fprintf(&sb, "\n- record_id=%s (seq %d, %s): %s", m.doc.rec.ID, m.doc.rec.Seq, role, snippet)
	}
	return sb.String()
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
								s = s[:runtime.AlignUTF8End(s, 64*1024)]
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
