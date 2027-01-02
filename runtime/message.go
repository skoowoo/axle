package runtime

import (
	"time"
	"unicode/utf8"
)

// --- Usage ---

type Usage struct {
	InputTokens      int `json:"inputTokens,omitempty"`
	OutputTokens     int `json:"outputTokens,omitempty"`
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
}

// PromptTokens returns total input tokens for a step without double-counting cached tokens.
// All built-in providers normalize InputTokens to total prompt tokens (including cache hits/writes).
func (u Usage) PromptTokens() int {
	cached := u.CacheReadTokens + u.CacheWriteTokens
	if u.InputTokens >= cached {
		return u.InputTokens
	}
	return cached
}

func (u Usage) Total() int {
	return u.PromptTokens() + u.OutputTokens
}

func (u *Usage) Add(o Usage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
}

// --- Messages & Content Blocks ---

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type BlockType string

const (
	BlockText       BlockType = "text"
	BlockThought    BlockType = "thought"
	BlockImage      BlockType = "image"
	BlockToolCall   BlockType = "tool_call"
	BlockToolResult BlockType = "tool_result"
)

type Message struct {
	ID        string         `json:"id,omitempty"`
	Role      Role           `json:"role"`
	Blocks    []ContentBlock `json:"blocks"`
	Model     string         `json:"model,omitempty"`
	Usage     *Usage         `json:"usage,omitempty"`
	Ephemeral bool           `json:"ephemeral,omitempty"`
	SteerMode SteerMode      `json:"-"`
	CreatedAt time.Time      `json:"createdAt"`
	Meta      map[string]any `json:"meta,omitempty"`
}

func (m Message) Text() string {
	var out string
	for _, b := range m.Blocks {
		if b.Type == BlockText {
			out += b.Text
		}
	}
	return out
}

func (m Message) ToolCalls() []ToolCall {
	var out []ToolCall
	for _, b := range m.Blocks {
		if b.Type == BlockToolCall && b.ToolCall != nil {
			out = append(out, *b.ToolCall)
		}
	}
	return out
}

type ContentBlock struct {
	Type              BlockType   `json:"type"`
	Text              string      `json:"text,omitempty"`
	Thought           string      `json:"thought,omitempty"`
	Signature         string      `json:"signature,omitempty"`         // provider thinking signature
	SignatureProvider string      `json:"signatureProvider,omitempty"` // provider ID that issued Signature
	MimeType          string      `json:"mimeType,omitempty"`
	ImageData         string      `json:"imageData,omitempty"` // base64
	BlobRef           string      `json:"blobRef,omitempty"`   // external content-addressed blob reference
	ToolCall          *ToolCall   `json:"toolCall,omitempty"`
	ToolResult        *ToolResult `json:"toolResult,omitempty"`
}

func TextBlock(text string) ContentBlock {
	return ContentBlock{Type: BlockText, Text: text}
}

func ThoughtBlock(thought string) ContentBlock {
	return ContentBlock{Type: BlockThought, Thought: thought}
}

func ImageBase64Block(mimeType, b64 string) ContentBlock {
	return ContentBlock{Type: BlockImage, MimeType: mimeType, ImageData: b64}
}

// --- Pure UTF-8 & Token Helpers ---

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
