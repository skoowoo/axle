package tool

import (
	"context"
	"fmt"
	"math"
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
	// maxSearchBlobBytes bounds how much of each externalized blob recall_history(query=...) scans.
	maxSearchBlobBytes = 64 * 1024
	// maxSearchTotalBlobBytes bounds total externalized blob bytes read from disk
	// during a single recall_history(query=...) call so long-running sessions stay fast.
	maxSearchTotalBlobBytes = 2 * 1024 * 1024
	// maxTimelineEntries caps the number of recent timeline rows returned by recall_history{}.
	maxTimelineEntries = 60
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
			var (
				records []runtime.Record
				err     error
			)
			if hr, ok := store.(runtime.SessionHistoryReader); ok {
				records, err = hr.LoadHistory(ctx, sessionID)
			} else {
				records, err = store.Load(ctx, sessionID)
			}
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

type compactedHistoryChecker interface {
	HasCompactedHistory(ctx context.Context, sessionID string) (bool, error)
}

func (s *recallToolSource) Tools(ctx context.Context, sc runtime.ToolSourceState) ([]runtime.Tool, error) {
	store := sc.Store
	if store == nil {
		store = s.store
	}
	if store == nil || sc.SessionID == "" {
		return nil, nil
	}
	if hc, ok := store.(compactedHistoryChecker); ok {
		has, err := hc.HasCompactedHistory(ctx, sc.SessionID)
		if err != nil || !has {
			return nil, nil
		}
		return []runtime.Tool{NewRecallTool(store, sc.SessionID)}, nil
	}
	recs, err := store.Load(ctx, sc.SessionID)
	if err != nil || !runtime.HasCompactedHistory(recs) {
		return nil, nil
	}
	return []runtime.Tool{NewRecallTool(store, sc.SessionID)}, nil
}

// NewRecallCueReminder returns a zero-cost RunReminder that scans compacted
// in-memory session records still present in the active log (including inline
// tool-result previews) for distinctive lexical matches against the current
// user prompt. It never reads archive files or externalized blobs from disk,
// and emits concise ephemeral tail cues pointing to recall_history without
// modifying StaticPrefix or cached history.
func NewRecallCueReminder() runtime.RunReminder {
	return runtime.RunReminderFunc(func(_ context.Context, state runtime.ReminderState) (string, error) {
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
		compacted := compactedRecords(state.Records)
		if len(compacted) == 0 {
			return "", nil
		}
		return buildRecallCueHint(compacted, tokens), nil
	})
}

func readBlobBounded(br runtime.BlobReader, ref string, maxBytes int) ([]byte, bool, error) {
	if br == nil || ref == "" {
		return nil, false, nil
	}
	if pr, ok := br.(runtime.BlobPrefixReader); ok && maxBytes > 0 {
		// Read maxBytes+1 so we know whether the underlying blob was truncated.
		data, err := pr.ReadBlobPrefix(ref, maxBytes+1)
		if err != nil {
			return nil, false, err
		}
		if len(data) > maxBytes {
			return data[:maxBytes], true, nil
		}
		return data, false, nil
	}
	data, err := br.ReadBlob(ref)
	if err != nil {
		return nil, false, err
	}
	if maxBytes > 0 && len(data) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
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

func searchRecords(records []runtime.Record, query string, limit int, br runtime.BlobReader) string {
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

// compactedRecords returns original message records that are no longer
// verbatim in the active LLM window (earlier turns folded by compaction).
func compactedRecords(records []runtime.Record) []runtime.Record {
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

// --- Lexical Cue Tokenizer & Smooth-IDF Scorer ---

type cueToken struct {
	term   string  // normalized lowercase token or 2-rune CJK bigram
	weight float64 // intrinsic signal weight (identifiers > acronyms/bigrams > plain words)
}

var asciiStopwords = map[string]struct{}{
	// 3-letter common English words
	"the": {}, "and": {}, "for": {}, "not": {}, "but": {}, "are": {}, "was": {},
	"has": {}, "had": {}, "can": {}, "may": {}, "all": {}, "any": {}, "one": {},
	"two": {}, "our": {}, "you": {}, "how": {}, "why": {}, "who": {}, "new": {},
	"now": {}, "out": {}, "use": {}, "get": {}, "set": {}, "run": {}, "add": {},
	"fix": {}, "try": {}, "see": {}, "let": {}, "put": {}, "way": {}, "too": {},
	"yes": {}, "off": {}, "via": {}, "per": {}, "etc": {}, "old": {},
	// 4+ letter common English words
	"this": {}, "that": {}, "with": {}, "from": {}, "have": {}, "will": {},
	"what": {}, "when": {}, "where": {}, "which": {}, "about": {}, "into": {},
	"your": {}, "they": {}, "them": {}, "then": {}, "than": {}, "there": {},
	"their": {}, "would": {}, "could": {}, "should": {}, "please": {}, "thanks": {},
	"thank": {}, "just": {}, "like": {}, "make": {}, "some": {}, "more": {},
	"also": {}, "only": {}, "very": {}, "need": {}, "want": {}, "does": {},
	"were": {}, "been": {}, "being": {}, "here": {}, "continue": {}, "check": {},
	"update": {}, "change": {}, "using": {}, "after": {}, "before": {},
}

var cjkStopBigrams = map[string]struct{}{
	// Chinese conversational/generic bigrams
	"一下": {}, "之前": {}, "前面": {}, "刚才": {}, "现在": {}, "这里": {}, "那里": {},
	"可以": {}, "需要": {}, "应该": {}, "问题": {}, "地方": {}, "时候": {}, "然后": {},
	"因为": {}, "所以": {}, "如果": {}, "但是": {}, "或者": {}, "已经": {}, "还是": {},
	"没有": {}, "不是": {}, "这个": {}, "那个": {}, "什么": {}, "怎么": {}, "怎样": {},
	"如何": {}, "关于": {}, "进行": {}, "继续": {}, "修改": {}, "检查": {}, "确认": {},
	"我们": {}, "你们": {}, "他们": {}, "回头": {}, "方案": {},
	// Japanese common functional/auxiliary bigrams (Hiragana + common Kanji)
	"して": {}, "した": {}, "する": {}, "ます": {}, "まし": {}, "です": {}, "ない": {},
	"ある": {}, "いる": {}, "こと": {}, "もの": {}, "それ": {}, "これ": {}, "あれ": {},
	"ここ": {}, "そこ": {}, "から": {}, "まで": {}, "ため": {}, "よう": {}, "など": {},
	"ので": {}, "のに": {}, "けど": {}, "でも": {}, "くだ": {}, "ださ": {}, "さい": {},
	"おい": {}, "どう": {}, "なっ": {}, "った": {}, "確認": {}, "修正": {}, "変更": {},
	// Korean common functional/conversational bigrams
	"이것": {}, "그것": {}, "다시": {}, "확인": {}, "해주": {}, "주세": {}, "세요": {},
	"해서": {}, "하는": {}, "있는": {}, "없는": {}, "니다": {}, "습니": {}, "으로": {},
	"에서": {}, "부터": {}, "까지": {}, "대한": {}, "문제": {}, "어떻": {}, "떻게": {},
}

type lexicalScript uint8

const (
	scriptNone lexicalScript = iota
	scriptASCII
	scriptHan
	scriptKatakana
	scriptHiragana
	scriptHangul
)

// extractCueTokens splits mixed ASCII and CJK (Chinese, Japanese Kanji/Kana,
// Korean Hangul) user input into distinctive lexical tokens: compound ASCII
// identifiers/paths, camelCase/delimiter sub-tokens, and CJK character bigrams.
func extractCueTokens(text string) []cueToken {
	const maxQueryTokens = 32
	seen := make(map[string]int, 32)
	var tokens []cueToken
	add := func(term string, weight float64) {
		if term == "" {
			return
		}
		if idx, exists := seen[term]; exists {
			if weight > tokens[idx].weight {
				tokens[idx].weight = weight
			}
			return
		}
		if len(tokens) >= maxQueryTokens {
			return
		}
		seen[term] = len(tokens)
		tokens = append(tokens, cueToken{term: term, weight: weight})
	}

	walkLexicalRuns(text, func(sc lexicalScript, run string) {
		if sc == scriptASCII {
			emitASCIITokens(run, true, add)
			return
		}
		emitCJKBigrams(sc, run, func(bg string) {
			add(bg, 1.2)
		})
	})
	return tokens
}

// indexRecordTokens builds the exact lexical token set of a compacted record
// using the same ASCII/camelCase/CJK-bigram tokenizer as extractCueTokens.
func indexRecordTokens(text string) map[string]struct{} {
	set := make(map[string]struct{}, 64)
	add := func(term string, _ float64) {
		if term != "" {
			set[term] = struct{}{}
		}
	}
	walkLexicalRuns(text, func(sc lexicalScript, run string) {
		if sc == scriptASCII {
			emitASCIITokens(run, false, add)
			return
		}
		emitCJKBigrams(sc, run, func(bg string) {
			set[bg] = struct{}{}
		})
	})
	return set
}

func classifyLexicalRune(r rune, prev lexicalScript) lexicalScript {
	switch {
	case isASCIIIdentChar(r):
		return scriptASCII
	case unicode.Is(unicode.Han, r):
		return scriptHan
	case unicode.Is(unicode.Katakana, r):
		return scriptKatakana
	case unicode.Is(unicode.Hiragana, r):
		return scriptHiragana
	case unicode.Is(unicode.Hangul, r):
		return scriptHangul
	case r == 'ー' && (prev == scriptKatakana || prev == scriptHiragana):
		// Keep Japanese prolonged sound mark attached to its Kana word (e.g. データベース).
		return prev
	default:
		return scriptNone
	}
}

// walkLexicalRuns partitions text into contiguous same-script runs across ASCII,
// Han, Katakana, Hiragana, and Hangul so identifiers embedded inside CJK text
// without spaces (e.g. "看一下runtime/compact.go的报错" or "キャッシュ設定") are
// cleanly separated without noisy cross-script boundary bigrams.
func walkLexicalRuns(text string, fn func(sc lexicalScript, run string)) {
	runes := []rune(text)
	for i := 0; i < len(runes); {
		sc := classifyLexicalRune(runes[i], scriptNone)
		if sc == scriptNone {
			i++
			continue
		}
		j := i + 1
		for j < len(runes) && classifyLexicalRune(runes[j], sc) == sc {
			j++
		}
		fn(sc, string(runes[i:j]))
		i = j
	}
}

func isASCIIIdentChar(r rune) bool {
	if r >= 128 {
		return false
	}
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '/' || r == '_' || r == '.' || r == '-' || r == ':' || r == '#'
}

func emitASCIITokens(raw string, isQuery bool, emit func(term string, weight float64)) {
	cleaned := strings.Trim(raw, "./:-")
	if cleaned == "" {
		return
	}
	// Trim leading '#' only when not followed by a digit (keep issue refs like #42).
	if strings.HasPrefix(cleaned, "#") {
		if len(cleaned) < 2 || cleaned[1] < '0' || cleaned[1] > '9' {
			cleaned = strings.TrimLeft(cleaned, "#")
		}
	}
	cleaned = strings.TrimRight(cleaned, "#")
	if len(cleaned) < 3 {
		return
	}

	lower := strings.ToLower(cleaned)
	if isAllDigits(cleaned) {
		// Require >=4 digits for bare numbers so timestamps/line numbers don't collide.
		if len(cleaned) >= 4 {
			emit(lower, 3.0)
		}
		return
	}

	highSignal := isHighSignalIdentifier(cleaned)
	if highSignal {
		emit(lower, 3.0)
	} else if _, stop := asciiStopwords[lower]; !stop {
		w := 1.0
		if len(cleaned) == 3 && isAllUpperASCII(cleaned) {
			w = 2.0
		}
		emit(lower, w)
	}

	// Emit camelCase and delimiter sub-tokens (e.g. "PostgreSQL" -> "postgre", "sql";
	// "cmd/gateway/retry.go" -> "cmd", "gateway", "retry") while plain words like
	// "import"/"report" stay atomic so "port" never false-matches them.
	parts := splitCompoundParts(cleaned)
	if len(parts) <= 1 {
		return
	}
	for _, part := range parts {
		pl := strings.ToLower(part)
		if len(pl) < 3 || pl == lower {
			continue
		}
		if isAllDigits(part) {
			if len(part) >= 4 {
				emit(pl, 2.5)
			}
			continue
		}
		if _, stop := asciiStopwords[pl]; stop {
			continue
		}
		w := 1.0
		if isQuery && isAllUpperASCII(part) && len(part) >= 3 {
			w = 2.0
		}
		emit(pl, w)
	}
}

func splitCompoundParts(s string) []string {
	var parts []string
	var cur []byte
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, string(cur))
			cur = cur[:0]
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '/' || c == '_' || c == '.' || c == '-' || c == ':' || c == '#' {
			flush()
			continue
		}
		if len(cur) > 0 && c >= 'A' && c <= 'Z' {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
			// Split at lower->Upper ("Postgre|SQL", "Compact|State") or Acronym|Word ("HTTPS|Proxy").
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || ((prev >= 'A' && prev <= 'Z') && nextLower) {
				flush()
			}
		}
		cur = append(cur, c)
	}
	flush()
	return parts
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAllUpperASCII(s string) bool {
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			return false
		}
		if c >= 'A' && c <= 'Z' {
			hasLetter = true
		}
	}
	return hasLetter
}

func isCJKFunctionalParticle(sc lexicalScript, r rune) bool {
	switch sc {
	case scriptHan:
		switch r {
		case '的', '了', '在', '是', '和', '与', '把', '被', '给', '对', '从', '到',
			'吗', '呢', '吧', '啊', '这', '那', '里', '中', '上', '下', '有', '不',
			'要', '请', '帮', '我', '你', '它', '们', '就', '再', '还', '也', '都',
			'很', '最', '更', '能', '会', '想', '看', '说', '做', '用', '去', '来',
			'过', '着', '之', '个', '些':
			return true
		}
	case scriptHiragana:
		switch r {
		case 'の', 'は', 'が', 'を', 'に', 'で', 'と', 'も', 'へ', 'や', 'か', 'ね', 'よ':
			return true
		}
	}
	return false
}

func emitCJKBigrams(sc lexicalScript, cjkRun string, emit func(bg string)) {
	var seg []rune
	flush := func() {
		if len(seg) >= 2 {
			for i := 0; i < len(seg)-1; i++ {
				bg := string(seg[i : i+2])
				if _, stop := cjkStopBigrams[bg]; !stop {
					emit(bg)
				}
			}
		}
		seg = seg[:0]
	}
	for _, r := range cjkRun {
		if isCJKFunctionalParticle(sc, r) {
			flush()
			continue
		}
		seg = append(seg, r)
	}
	flush()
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
	if hasDigit && (hasUpper || hasLower) {
		return true
	}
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

func buildRecallCueHint(compacted []runtime.Record, tokens []cueToken) string {
	type doc struct {
		rec      runtime.Record
		haystack string
		lower    string
		tokens   map[string]struct{}
	}
	docs := make([]doc, 0, len(compacted))
	df := make([]int, len(tokens))
	for _, r := range compacted {
		h := recordSearchText(r, nil, nil)
		if h == "" {
			continue
		}
		tset := indexRecordTokens(h)
		if len(tset) == 0 {
			continue
		}
		docs = append(docs, doc{
			rec:      r,
			haystack: h,
			lower:    strings.ToLower(h),
			tokens:   tset,
		})
		for ti, tok := range tokens {
			if _, ok := tset[tok.term]; ok {
				df[ti]++
			}
		}
	}
	n := len(docs)
	if n == 0 {
		return ""
	}

	type scoredMatch struct {
		doc      doc
		score    float64
		bestTerm string
	}
	const minScore = 2.8
	var matches []scoredMatch
	for _, d := range docs {
		var score float64
		bestPts := -1.0
		bestTerm := ""
		for ti, tok := range tokens {
			if df[ti] == 0 {
				continue
			}
			// Ignore overly common terms when enough compacted records exist.
			if n >= 4 && df[ti]*10 > n*6 {
				continue
			}
			if _, ok := d.tokens[tok.term]; !ok {
				continue
			}
			idf := 1.0 + math.Log(float64(n+1)/float64(df[ti]+1))
			pts := tok.weight * idf
			score += pts
			if pts > bestPts {
				bestPts = pts
				bestTerm = tok.term
			}
		}
		if score >= minScore && bestTerm != "" {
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

func needsBlobSearchRead(tr *runtime.ToolResult, txt string) bool {
	if tr == nil || tr.BlobRef == "" {
		return false
	}
	if tr.ByteCount > 0 {
		return tr.ByteCount > len(txt)
	}
	return len(txt) < 4096
}

func recordSearchText(r runtime.Record, br runtime.BlobReader, blobBudget *int) string {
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
