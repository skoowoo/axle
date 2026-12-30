package runtime

import "unicode/utf8"

// AlignUTF8End returns the largest valid UTF-8 boundary <= idx in s.
func AlignUTF8End(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(s) {
		return len(s)
	}
	for idx > 0 && !utf8.RuneStart(s[idx]) {
		idx--
	}
	return idx
}

// AlignUTF8Start returns the smallest valid UTF-8 boundary >= idx in s.
func AlignUTF8Start(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(s) {
		return len(s)
	}
	for idx < len(s) && !utf8.RuneStart(s[idx]) {
		idx++
	}
	return idx
}

// EstimateTextTokens estimates token count for text (~4 ASCII chars/token,
// ~1.5 tokens per CJK/non-ASCII rune). Shared by compaction and context diagnostics.
func EstimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	ascii := 0
	nonASCII := 0
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			ascii++
			i++
		} else {
			_, sz := utf8.DecodeRuneInString(s[i:])
			nonASCII++
			i += sz
		}
	}
	return ascii/4 + (nonASCII*3+1)/2
}
