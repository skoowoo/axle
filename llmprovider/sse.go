package llmprovider

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// usageWatermarks converts cumulative per-chunk Usage snapshots (as emitted by
// Anthropic and Gemini streams) into strictly monotonic positive deltas so
// partial/non-monotonic final chunks never double-count prior tokens.
type usageWatermarks struct {
	last runtime.Usage
}

func (w *usageWatermarks) delta(cur runtime.Usage) (runtime.Usage, bool) {
	merged := w.last
	if cur.InputTokens > merged.InputTokens {
		merged.InputTokens = cur.InputTokens
	}
	if cur.OutputTokens > merged.OutputTokens {
		merged.OutputTokens = cur.OutputTokens
	}
	if cur.CacheReadTokens > merged.CacheReadTokens {
		merged.CacheReadTokens = cur.CacheReadTokens
	}
	if cur.CacheWriteTokens > merged.CacheWriteTokens {
		merged.CacheWriteTokens = cur.CacheWriteTokens
	}
	d := runtime.Usage{
		InputTokens:      merged.InputTokens - w.last.InputTokens,
		OutputTokens:     merged.OutputTokens - w.last.OutputTokens,
		CacheReadTokens:  merged.CacheReadTokens - w.last.CacheReadTokens,
		CacheWriteTokens: merged.CacheWriteTokens - w.last.CacheWriteTokens,
	}
	w.last = merged
	return d, d.Total() > 0
}

// decodeJSONObject parses raw as a JSON object, falling back to an empty object
// whenever raw is empty, invalid, "null", or a non-object JSON value.
func decodeJSONObject(raw json.RawMessage) map[string]any {
	if len(raw) > 0 {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil && obj != nil {
			return obj
		}
	}
	return map[string]any{}
}

// decodeToolSchema parses raw into a JSON schema value, falling back to an empty
// object schema when raw is empty, invalid, or "null".
func decodeToolSchema(raw json.RawMessage) any {
	if len(raw) > 0 {
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
			return parsed
		}
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

type sseEvent struct {
	Event string
	Data  string
}

type sseScanner struct {
	sc *bufio.Scanner
}

func newSSEScanner(r io.Reader) *sseScanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	return &sseScanner{sc: sc}
}

func (s *sseScanner) Next() (sseEvent, error) {
	var ev sseEvent
	var dataLines []string
	for s.sc.Scan() {
		line := strings.TrimRight(s.sc.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 || ev.Event != "" {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "event":
			ev.Event = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}
	if err := s.sc.Err(); err != nil {
		return sseEvent{}, err
	}
	if len(dataLines) > 0 || ev.Event != "" {
		ev.Data = strings.Join(dataLines, "\n")
		return ev, nil
	}
	return sseEvent{}, io.EOF
}
