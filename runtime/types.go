package runtime

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ErrorKind classifies provider and runtime failures into stable, product-usable categories.
type ErrorKind string

const (
	ErrKindAuth            ErrorKind = "auth"
	ErrKindRateLimit       ErrorKind = "rate_limit"
	ErrKindContextOverflow ErrorKind = "context_overflow"
	ErrKindBadRequest      ErrorKind = "bad_request"
	ErrKindServer          ErrorKind = "server"
	ErrKindNetwork         ErrorKind = "network"
	ErrKindUnknown         ErrorKind = "unknown"
)

// ClassifiedError is implemented by provider or tool errors to expose structured
// error classification and retryability to the runtime and EventSinks.
type ClassifiedError interface {
	error
	ErrorKind() ErrorKind
	Retryable() bool
}

// ClassifyError extracts structured ErrorKind and retryability from err.
func ClassifyError(err error) (ErrorKind, bool) {
	if err == nil {
		return "", false
	}
	var ce ClassifiedError
	if errors.As(err, &ce) {
		return ce.ErrorKind(), ce.Retryable()
	}
	var r interface{ Retryable() bool }
	if errors.As(err, &r) {
		return ErrKindUnknown, r.Retryable()
	}
	return ErrKindUnknown, false
}

// StopReason identifies why an Agent run terminated.
type StopReason string

// Standard RunResult.StopReason and Event.StopReason values.
const (
	StopEndTurn     StopReason = "end_turn"
	StopMaxSteps    StopReason = "max_steps"
	StopMaxTokens   StopReason = "max_tokens"
	StopTokenBudget StopReason = "token_budget"
	StopMaxDuration StopReason = "max_duration"
	StopDoomLoop    StopReason = "doom_loop"
	StopRefusal     StopReason = "refusal"
	StopSuspended   StopReason = "suspended"
	StopCancelled   StopReason = "cancelled"
	StopError       StopReason = "error"
)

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

type ReasoningEffort string

const (
	ReasoningNone   ReasoningEffort = "none"
	ReasoningLow    ReasoningEffort = "low"
	ReasoningMedium ReasoningEffort = "medium"
	ReasoningHigh   ReasoningEffort = "high"
	ReasoningMax    ReasoningEffort = "max"

	// DefaultReasoning is the default normalized reasoning effort when unspecified.
	DefaultReasoning = ReasoningMedium
)

// ReasoningEfforts returns all normalized reasoning effort levels in ascending order.
func ReasoningEfforts() []ReasoningEffort {
	return []ReasoningEffort{
		ReasoningNone,
		ReasoningLow,
		ReasoningMedium,
		ReasoningHigh,
		ReasoningMax,
	}
}

// ParseReasoningEffort parses a normalized reasoning effort level:
// none, low, medium, high, or max.
func ParseReasoningEffort(s string) (ReasoningEffort, bool) {
	switch ReasoningEffort(strings.ToLower(strings.TrimSpace(s))) {
	case ReasoningNone:
		return ReasoningNone, true
	case ReasoningLow:
		return ReasoningLow, true
	case ReasoningMedium:
		return ReasoningMedium, true
	case ReasoningHigh:
		return ReasoningHigh, true
	case ReasoningMax:
		return ReasoningMax, true
	default:
		return "", false
	}
}

// NormalizeReasoningEffort returns r as a normalized ReasoningEffort, falling back
// to DefaultReasoning ("medium") when r is empty or unrecognized.
func NormalizeReasoningEffort(r ReasoningEffort) ReasoningEffort {
	if parsed, ok := ParseReasoningEffort(string(r)); ok {
		return parsed
	}
	return DefaultReasoning
}

type Location struct {
	Path   string `json:"path"`
	Action string `json:"action,omitempty"` // "read" | "write"
	Line   int    `json:"line,omitempty"`
}

// ApprovalScope describes a reusable session or persistent approval scope.
type ApprovalScope struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
}

// ApprovalInfo carries structured approval metadata (danger flag, reusable
// scopes, and batch sub-operations) attached to a ToolCall when prompting
// an Approver.
type ApprovalInfo struct {
	Dangerous  bool            `json:"dangerous,omitempty"`
	Scopes     []ApprovalScope `json:"scopes,omitempty"`
	BatchItems []string        `json:"batchItems,omitempty"`
}

type ToolCall struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Input             json.RawMessage  `json:"input"`
	ReadOnly          bool             `json:"readOnly,omitempty"`
	Destructive       bool             `json:"destructive,omitempty"`
	Resources         []ResourceAccess `json:"resources,omitempty"`
	Approval          *ApprovalInfo    `json:"approval,omitempty"`
	Signature         string           `json:"signature,omitempty"`
	SignatureProvider string           `json:"signatureProvider,omitempty"`
	Meta              map[string]any   `json:"meta,omitempty"`
}

type ToolResult struct {
	ToolCallID string         `json:"toolCallId"`
	Name       string         `json:"name,omitempty"`
	Content    string         `json:"content"`
	Blocks     []ContentBlock `json:"blocks,omitempty"`
	BlobRef    string         `json:"blobRef,omitempty"`
	ByteCount  int            `json:"byteCount,omitempty"`
	IsError    bool           `json:"isError,omitempty"`
	Locations  []Location     `json:"locations,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

// TextContent returns the textual representation of the tool result.
func (r ToolResult) TextContent() string {
	if r.Content != "" {
		return r.Content
	}
	var out string
	for _, b := range r.Blocks {
		if b.Type == BlockText && b.Text != "" {
			if out != "" {
				out += "\n"
			}
			out += b.Text
		}
	}
	return out
}

// ContentBlocks returns multimodal blocks for the tool result, falling back to a single text block.
func (r ToolResult) ContentBlocks() []ContentBlock {
	if len(r.Blocks) > 0 {
		return r.Blocks
	}
	if r.Content != "" {
		return []ContentBlock{TextBlock(r.Content)}
	}
	return nil
}

// HasImages reports whether this tool result contains at least one image block.
func (r ToolResult) HasImages() bool {
	for _, b := range r.Blocks {
		if b.Type == BlockImage && b.ImageData != "" {
			return true
		}
	}
	return false
}

// ResponseFormat constrains the model's output to a JSON Schema.
type ResponseFormat struct {
	Name   string          `json:"name,omitempty"`
	Schema json.RawMessage `json:"schema,omitempty"`
	Strict bool            `json:"strict,omitempty"`
}

type ContentBlock struct {
	Type              BlockType   `json:"type"`
	Text              string      `json:"text,omitempty"`
	Thought           string      `json:"thought,omitempty"`
	Signature         string      `json:"signature,omitempty"`         // provider thinking signature
	SignatureProvider string      `json:"signatureProvider,omitempty"` // provider ID that issued Signature
	MimeType          string      `json:"mimeType,omitempty"`
	ImageData         string      `json:"imageData,omitempty"` // base64
	ImagePath         string      `json:"imagePath,omitempty"`
	BlobRef           string      `json:"blobRef,omitempty"` // external content-addressed blob reference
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

type Message struct {
	ID        string         `json:"id,omitempty"`
	Role      Role           `json:"role"`
	Blocks    []ContentBlock `json:"blocks"`
	Model     string         `json:"model,omitempty"`
	Usage     *Usage         `json:"usage,omitempty"`
	Ephemeral bool           `json:"ephemeral,omitempty"`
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

type RecordKind string

const (
	RecordMessage RecordKind = "message"
	RecordCompact RecordKind = "compact"
	RecordPrune   RecordKind = "prune"
	RecordMeta    RecordKind = "meta"
	RecordSuspend RecordKind = "suspend"
	RecordResume  RecordKind = "resume"
)

// ForkOrigin identifies the parent session and record from which a forked session branched.
type ForkOrigin struct {
	SessionID string `json:"sessionId"`
	RecordID  string `json:"recordId,omitempty"`
}

// Record is one immutable entry in an append-only linear session log.
type Record struct {
	ID          string             `json:"id"`
	Seq         int64              `json:"seq,omitempty"`
	Kind        RecordKind         `json:"kind"`
	Message     *Message           `json:"message,omitempty"`
	Summary     string             `json:"summary,omitempty"`
	KeepFrom    string             `json:"keepFrom,omitempty"`   // live-tail record kept verbatim after compact
	PruneUpTo   string             `json:"pruneUpTo,omitempty"`  // L1 watermark: fold large tool outputs at or before this record
	ForkedFrom  *ForkOrigin        `json:"forkedFrom,omitempty"` // lineage metadata when forked from another session
	Suspend     *SuspendCheckpoint `json:"suspend,omitempty"`
	ResumeToken string             `json:"resumeToken,omitempty"`
	SteerMode   SteerMode          `json:"steerMode,omitempty"`
	CreatedAt   time.Time          `json:"createdAt"`
	Meta        map[string]any     `json:"meta,omitempty"`
}

type EventType string

const (
	EventRunStart     EventType = "run_start"
	EventStepStart    EventType = "step_start"
	EventStepEnd      EventType = "step_end"
	EventTextDelta    EventType = "text_delta"
	EventThoughtDelta EventType = "thought_delta"
	EventToolStart    EventType = "tool_start"
	EventToolEnd      EventType = "tool_end"
	EventCompactStart EventType = "compact_start"
	EventCompactEnd   EventType = "compact_end"
	EventUsage        EventType = "usage"
	EventStatus       EventType = "status"
	EventSteer        EventType = "steer"
	EventSuspended    EventType = "suspended"
	EventSubAgent     EventType = "subagent"
	EventError        EventType = "error"
	EventRunEnd       EventType = "run_end"
)

// CompactInfo carries structured context compaction telemetry on EventCompactEnd.
type CompactInfo struct {
	BeforeTokens int    `json:"beforeTokens,omitempty"`
	AfterTokens  int    `json:"afterTokens,omitempty"`
	KeepFrom     string `json:"keepFrom,omitempty"`
}

// SubAgentEvent wraps a child sub-agent event forwarded to the parent's EventSink.
type SubAgentEvent struct {
	Name       string `json:"name"`
	ToolCallID string `json:"toolCallId,omitempty"`
	Event      Event  `json:"event"`
}

type Event struct {
	Type          EventType      `json:"type"`
	RunID         string         `json:"runId,omitempty"`
	SessionID     string         `json:"sessionId,omitempty"`
	Step          int            `json:"step,omitempty"`
	Delta         string         `json:"delta,omitempty"`
	Status        string         `json:"status,omitempty"`
	Message       *Message       `json:"message,omitempty"`
	ToolCall      *ToolCall      `json:"toolCall,omitempty"`
	ToolResult    *ToolResult    `json:"toolResult,omitempty"`
	PendingAction *PendingAction `json:"pending,omitempty"`
	SubAgent      *SubAgentEvent `json:"subagent,omitempty"`
	Compact       *CompactInfo   `json:"compact,omitempty"`
	Usage         *Usage         `json:"usage,omitempty"`
	DurationMs    int64          `json:"durationMs,omitempty"`
	TTFTMs        int64          `json:"ttftMs,omitempty"`
	Error         string         `json:"error,omitempty"`
	ErrorKind     ErrorKind      `json:"errorKind,omitempty"`
	Retryable     bool           `json:"retryable,omitempty"`
	StopReason    StopReason     `json:"stopReason,omitempty"`
	Meta          map[string]any `json:"meta,omitempty"`
}
