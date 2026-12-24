package provider

import "strings"

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

type thinkPiece struct {
	thought bool
	text    string
}

// thinkSplitter separates optional <think>…</think> spans from visible content.
// Hybrid thinking models sometimes leak chain-of-thought into delta.content,
// either wrapped in tags or closed by a bare </think>.
type thinkSplitter struct {
	enabled bool
	inThink bool
	buf     string
}

func (s *thinkSplitter) Push(chunk string) []thinkPiece {
	if chunk == "" {
		return nil
	}
	if !s.enabled {
		return []thinkPiece{{text: chunk}}
	}
	s.buf += chunk
	return s.drain(false)
}

func (s *thinkSplitter) Flush() []thinkPiece {
	if !s.enabled {
		return nil
	}
	return s.drain(true)
}

func (s *thinkSplitter) drain(flush bool) []thinkPiece {
	var out []thinkPiece
	emit := func(thought bool, text string) {
		if text == "" {
			return
		}
		out = append(out, thinkPiece{thought: thought, text: text})
	}

	for {
		if s.inThink {
			if i := strings.Index(s.buf, thinkClose); i >= 0 {
				emit(true, s.buf[:i])
				s.buf = s.buf[i+len(thinkClose):]
				s.inThink = false
				continue
			}
			if flush {
				emit(true, s.buf)
				s.buf = ""
				return out
			}
			keep := partialTagSuffix(s.buf, thinkClose)
			emit(true, s.buf[:len(s.buf)-len(keep)])
			s.buf = keep
			return out
		}

		openAt := strings.Index(s.buf, thinkOpen)
		closeAt := strings.Index(s.buf, thinkClose)
		switch {
		case openAt >= 0 && (closeAt < 0 || openAt < closeAt):
			emit(false, s.buf[:openAt])
			s.buf = s.buf[openAt+len(thinkOpen):]
			s.inThink = true
		case closeAt >= 0:
			// Bare closer: prefix is leaked reasoning.
			emit(true, s.buf[:closeAt])
			s.buf = s.buf[closeAt+len(thinkClose):]
		default:
			if flush {
				emit(false, s.buf)
				s.buf = ""
				return out
			}
			keep := partialTagSuffix(s.buf, thinkOpen, thinkClose)
			emit(false, s.buf[:len(s.buf)-len(keep)])
			s.buf = keep
			return out
		}
	}
}

func partialTagSuffix(s string, tags ...string) string {
	max := 0
	for _, tag := range tags {
		limit := len(tag) - 1
		if limit > len(s) {
			limit = len(s)
		}
		for n := 1; n <= limit; n++ {
			if strings.HasSuffix(s, tag[:n]) && n > max {
				max = n
			}
		}
	}
	if max == 0 {
		return ""
	}
	return s[len(s)-max:]
}

func deltaText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var b strings.Builder
		for _, item := range t {
			m, _ := item.(map[string]any)
			if s, _ := m["text"].(string); s != "" {
				b.WriteString(s)
			}
		}
		return b.String()
	default:
		return ""
	}
}
