package observe

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

// RequestStats summarizes the size, estimated token distribution, and cache-prefix hash
// of an assembled runtime.ModelRequest.
type RequestStats struct {
	PrefixHash     string `json:"prefixHash"`
	SystemChars    int    `json:"systemChars"`
	ToolChars      int    `json:"toolChars"`
	HistoryChars   int    `json:"historyChars"`
	ThoughtChars   int    `json:"thoughtChars,omitempty"`
	ReminderChars  int    `json:"reminderChars"`
	SystemTokens   int    `json:"systemTokens"`
	ToolTokens     int    `json:"toolTokens"`
	HistoryTokens  int    `json:"historyTokens"`
	ThoughtTokens  int    `json:"thoughtTokens,omitempty"`
	ReminderTokens int    `json:"reminderTokens"`
	TotalTokens    int    `json:"totalTokens"`
	ToolCount      int    `json:"toolCount"`
	MessageCount   int    `json:"messageCount"`
	HasReminder    bool   `json:"hasReminder"`
}

// AnalyzeRequest computes size/token breakdowns and a byte-stable PrefixHash
// over StaticPrefix and Tools so developers can verify prompt-cache stability across steps.
func AnalyzeRequest(req runtime.ModelRequest) RequestStats {
	st := RequestStats{
		PrefixHash:   prefixHash(req),
		SystemChars:  len(req.System.StaticPrefix) + len(req.System.DynamicSuffix),
		SystemTokens: estimateTextTokens(req.System.StaticPrefix) + estimateTextTokens(req.System.DynamicSuffix),
		ToolCount:    len(req.Tools),
		MessageCount: len(req.Messages),
	}
	for _, t := range req.Tools {
		st.ToolChars += len(t.Name) + len(t.Description) + len(t.InputSchema)
		st.ToolTokens += estimateTextTokens(t.Name) + estimateTextTokens(t.Description) + len(t.InputSchema)/4
	}
	for i, m := range req.Messages {
		chars, toks, thoughtChars, thoughtToks := analyzeMessage(m)
		if i == len(req.Messages)-1 && isEphemeralReminderMessage(m) {
			st.HasReminder = true
			st.ReminderChars += chars
			st.ReminderTokens += toks
			continue
		}
		st.HistoryChars += chars
		st.HistoryTokens += toks
		st.ThoughtChars += thoughtChars
		st.ThoughtTokens += thoughtToks
	}
	st.TotalTokens = st.SystemTokens + st.ToolTokens + st.HistoryTokens + st.ReminderTokens
	return st
}

func prefixHash(req runtime.ModelRequest) string {
	h := sha256.New()
	_, _ = h.Write([]byte(req.System.StaticPrefix))
	_, _ = h.Write([]byte{0})
	for _, t := range req.Tools {
		_, _ = h.Write([]byte(t.Name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(t.Description))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(t.InputSchema)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:8]
}

func isEphemeralReminderMessage(m runtime.Message) bool {
	if m.Role != runtime.RoleUser {
		return false
	}
	if m.Ephemeral {
		return true
	}
	txt := strings.TrimSpace(m.Text())
	return strings.HasPrefix(txt, "<system-reminder>") && strings.HasSuffix(txt, "</system-reminder>")
}

func analyzeMessage(m runtime.Message) (chars, tokens, thoughtChars, thoughtTokens int) {
	for _, b := range m.Blocks {
		if b.Text != "" {
			chars += len(b.Text)
			tokens += estimateTextTokens(b.Text)
		}
		if b.Thought != "" {
			thoughtChars += len(b.Thought)
			thoughtTokens += estimateTextTokens(b.Thought)
		}
		if b.ToolCall != nil {
			chars += len(b.ToolCall.Name) + len(b.ToolCall.Input)
			tokens += estimateTextTokens(b.ToolCall.Name) + len(b.ToolCall.Input)/4
		}
		if b.ToolResult != nil {
			chars += len(b.ToolResult.Name)
			tokens += estimateTextTokens(b.ToolResult.Name)
			if len(b.ToolResult.Blocks) > 0 {
				for _, tb := range b.ToolResult.Blocks {
					if tb.Text != "" {
						chars += len(tb.Text)
						tokens += estimateTextTokens(tb.Text)
					}
					if tb.Type == runtime.BlockImage {
						chars += 1024
						tokens += 1000
					}
				}
			} else if b.ToolResult.Content != "" {
				chars += len(b.ToolResult.Content)
				tokens += estimateTextTokens(b.ToolResult.Content)
			}
		}
		if b.Type == runtime.BlockImage {
			chars += 1024
			tokens += 1000
		}
	}
	return chars, tokens, thoughtChars, thoughtTokens
}

func estimateTextTokens(s string) int {
	return runtime.EstimateTextTokens(s)
}
