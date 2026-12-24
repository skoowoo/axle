// Package output implements agent-friendly terminal output sanitization and
// bounded streaming capture with lazy artifact spilling.
package output

import "bytes"

// Sanitize strips ANSI escape sequences (CSI, OSC, 2-byte ESC) and collapses
// terminal carriage-return progress overwrites (\r without \n) in a single pass.
//
// Fast path: if data contains neither ESC (0x1b) nor CR (0x0d), it returns data
// untouched with 0 allocations.
func Sanitize(data []byte) []byte {
	if !needsSanitize(data) {
		return data
	}

	out := make([]byte, 0, len(data))
	lineStart := 0
	n := len(data)

	for i := 0; i < n; {
		b := data[i]

		// Strip ANSI / VT100 escape sequences.
		if b == 0x1b {
			i = skipEscapeSeq(data, i)
			continue
		}

		// Handle carriage returns:
		// - "\r\n" -> normalize to "\n"
		// - bare "\r" (progress bar overwrite) -> rewind current line to lineStart
		if b == '\r' {
			if i+1 < n && data[i+1] == '\n' {
				out = append(out, '\n')
				lineStart = len(out)
				i += 2
				continue
			}
			// Bare \r: if next byte isn't end-of-buffer, overwrite current line.
			if i+1 < n {
				out = out[:lineStart]
			}
			i++
			continue
		}

		out = append(out, b)
		if b == '\n' {
			lineStart = len(out)
		}
		i++
	}
	return out
}

// SanitizeString sanitizes a string, returning s directly without allocation
// when no escape sequences or carriage returns are present.
func SanitizeString(s string) string {
	if !needsSanitizeString(s) {
		return s
	}
	return string(Sanitize([]byte(s)))
}

func needsSanitize(data []byte) bool {
	return bytes.IndexByte(data, 0x1b) >= 0 || bytes.IndexByte(data, '\r') >= 0
}

func needsSanitizeString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b || s[i] == '\r' {
			return true
		}
	}
	return false
}

// skipEscapeSeq advances past an ESC sequence starting at data[i] == 0x1b.
func skipEscapeSeq(data []byte, i int) int {
	n := len(data)
	i++ // skip ESC
	if i >= n {
		return n
	}
	switch data[i] {
	case '[': // CSI: ESC [ params intermediate final (0x40..0x7E)
		i++
		for i < n {
			c := data[i]
			i++
			if c >= 0x40 && c <= 0x7e {
				return i
			}
		}
		return n
	case ']': // OSC: ESC ] ... (BEL or ST = ESC \)
		i++
		for i < n {
			if data[i] == 0x07 {
				return i + 1
			}
			if data[i] == 0x1b && i+1 < n && data[i+1] == '\\' {
				return i + 2
			}
			i++
		}
		return n
	case '(', ')', '*', '+': // Character set selection (3-byte)
		if i+1 < n {
			return i + 2
		}
		return n
	default: // 2-byte ESC sequence
		return i + 1
	}
}
