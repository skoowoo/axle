package session

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session/store"
)

// NewRecallCueReminder returns a zero-cost Reminder that scans compacted
// in-memory session records still present in the active log (including inline
// tool-result previews) for distinctive lexical matches against the current
// user prompt. It never reads archive files or externalized blobs from disk,
// and emits concise ephemeral tail cues pointing to recall_history without
// modifying StaticPrefix or cached history.
func NewRecallCueReminder(store runtime.SessionStore) runtime.Reminder {
	return runtime.ReminderFunc(func(ctx context.Context, state runtime.ReminderState) (string, error) {
		if store == nil || state.SessionID == "" {
			return "", nil
		}
		if hc, ok := store.(CompactionChecker); ok {
			has, err := hc.HasCompactedHistory(ctx, state.SessionID)
			if err != nil || !has {
				return "", nil
			}
		}
		records, err := store.Load(ctx, state.SessionID)
		if err != nil || !HasCompactedHistory(records) {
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
		compacted := compactedRecords(records)
		if len(compacted) == 0 {
			return "", nil
		}
		return buildRecallCueHint(compacted, tokens), nil
	})
}

// compactedRecords returns original message records that are no longer
// verbatim in the active LLM window (earlier turns folded by compaction).
func compactedRecords(records []runtime.Record) []runtime.Record {
	lastCompact, keepFrom := store.CompactWindowBounds(records)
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
