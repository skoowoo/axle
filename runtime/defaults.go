package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// MinimalPromptComposer is a minimal, tool-agnostic fallback assembling StaticPrefix
// from Instructions and ProjectContext. Use prompt.NewComposer() (wired automatically
// by axle.Open) for the full 5-section workspace/skills prompt template.
func MinimalPromptComposer(_ context.Context, s PromptState) (SystemPrompt, error) {
	var parts []string
	if trimmed := strings.TrimSpace(s.Instructions); trimmed != "" {
		parts = append(parts, trimmed)
	}
	if trimmed := strings.TrimSpace(s.ProjectContext); trimmed != "" {
		parts = append(parts, trimmed)
	}
	return SystemPrompt{
		StaticPrefix: strings.Join(parts, "\n\n"),
	}, nil
}

func DefaultHistoryView(_ context.Context, records []Record) ([]Message, error) {
	return projectRecords(records), nil
}

// sanitizeHistory repairs broken tool_call / tool_result pairings (e.g. after a crash
// or partial persistence) so providers never reject resumed sessions with 400 errors.
func sanitizeHistory(msgs []Message) []Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == RoleTool {
			// Orphaned tool result without a preceding assistant tool_call turn.
			continue
		}
		out = append(out, m)
		if m.Role != RoleAssistant {
			continue
		}
		calls := m.ToolCalls()
		if len(calls) == 0 {
			continue
		}
		expected := make(map[string]ToolCall, len(calls))
		for _, c := range calls {
			expected[c.ID] = c
		}
		seen := make(map[string]bool, len(calls))
		var toolBlocks []ContentBlock
		for i+1 < len(msgs) && msgs[i+1].Role == RoleTool {
			i++
			for _, b := range msgs[i].Blocks {
				if b.Type == BlockToolResult && b.ToolResult != nil {
					if _, ok := expected[b.ToolResult.ToolCallID]; ok && !seen[b.ToolResult.ToolCallID] {
						seen[b.ToolResult.ToolCallID] = true
						toolBlocks = append(toolBlocks, b)
					}
				}
			}
		}
		for _, c := range calls {
			if !seen[c.ID] {
				tr := ToolResult{
					ToolCallID: c.ID,
					Name:       c.Name,
					Content:    "[tool execution interrupted]",
					IsError:    true,
				}
				toolBlocks = append(toolBlocks, ContentBlock{Type: BlockToolResult, ToolResult: &tr})
			}
		}
		if len(toolBlocks) > 0 {
			out = append(out, Message{
				Role:      RoleTool,
				Blocks:    toolBlocks,
				CreatedAt: m.CreatedAt,
			})
		}
	}
	return out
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
	// ~4 ASCII chars per token; ~1.5 tokens per CJK/non-ASCII rune.
	return ascii/4 + (nonASCII*3+1)/2
}

func estimateToolsTokens(tools []ToolSpec) int {
	tokens := 0
	for _, t := range tools {
		tokens += EstimateTextTokens(t.Name) + EstimateTextTokens(t.Description) + len(t.InputSchema)/4 + 16
	}
	return tokens
}

func DefaultTokenEstimator(sys SystemPrompt, msgs []Message, last Usage) int {
	tokens := EstimateTextTokens(sys.StaticPrefix)
	for _, m := range msgs {
		for _, b := range m.Blocks {
			tokens += EstimateTextTokens(b.Text) + EstimateTextTokens(b.Thought)
			if b.ToolCall != nil {
				tokens += EstimateTextTokens(b.ToolCall.Name) + len(b.ToolCall.Input)/4 + 8
			}
			if b.ToolResult != nil {
				if len(b.ToolResult.Blocks) > 0 {
					for _, tb := range b.ToolResult.Blocks {
						tokens += EstimateTextTokens(tb.Text)
						if tb.Type == BlockImage {
							tokens += 1000
						}
					}
				} else {
					tokens += EstimateTextTokens(b.ToolResult.Content)
				}
			}
			if b.Type == BlockImage {
				tokens += 1000
			}
		}
	}
	if prompt := last.PromptTokens(); prompt > tokens {
		return prompt
	}
	return tokens
}

func DefaultPermissionChecker(_ context.Context, call ToolCall, spec ToolSpec) (PermissionDecision, error) {
	if spec.ReadOnly {
		return PermissionDecision{Action: PermissionAllow}, nil
	}
	return PermissionDecision{Action: PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
}

func DefaultRetryPolicy(attempt int, err error) RetryDecision {
	if attempt >= 3 || err == nil || !retryableError(err) {
		return RetryDecision{}
	}
	return RetryDecision{Retry: true, Delay: 400 * time.Millisecond * time.Duration(1<<attempt)}
}

func retryableError(err error) bool {
	if _, retryable := ClassifyError(err); retryable {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && (ne.Timeout() || ne.Temporary())
}

// defaultMaxToolOutputChars leaves headroom above agsh's default 32 KiB output budget
// so agsh-truncated outputs (32 KiB + omission marker + optional [cwd: ...] trailer)
// are not double-truncated by runtime's fallback truncator.
const defaultMaxToolOutputChars = 36 * 1024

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

func DefaultOutputTruncator(_ string, output string) string {
	if len(output) <= defaultMaxToolOutputChars {
		return output
	}
	head := AlignUTF8End(output, defaultMaxToolOutputChars*2/3)
	tailStart := AlignUTF8Start(output, len(output)-defaultMaxToolOutputChars/3)
	dropped := tailStart - head
	if dropped <= 0 {
		return output
	}
	return output[:head] + fmt.Sprintf("\n\n... [%d bytes truncated] ...\n\n", dropped) + output[tailStart:]
}

// EphemeralSessionStore is a thread-safe non-persistent SessionStore kept in RAM
// for runtime defaults, isolated sub-agents, and NoPersist runs.
type EphemeralSessionStore struct {
	mu        sync.RWMutex
	sessions  map[string][]Record
	compacted map[string]bool
}

// NewEphemeralSessionStore returns a thread-safe non-persistent SessionStore.
func NewEphemeralSessionStore() *EphemeralSessionStore {
	return &EphemeralSessionStore{
		sessions:  map[string][]Record{},
		compacted: map[string]bool{},
	}
}

func (s *EphemeralSessionStore) OpenOrCreate(_ context.Context, sessionID string, _ SessionMeta) (string, error) {
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]Record{}
	}
	if _, ok := s.sessions[sessionID]; !ok {
		s.sessions[sessionID] = nil
	}
	return sessionID, nil
}

func (s *EphemeralSessionStore) Append(_ context.Context, sessionID string, rec Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string][]Record{}
	}
	s.sessions[sessionID] = append(s.sessions[sessionID], rec)
	if rec.Kind == RecordCompact && strings.TrimSpace(rec.Summary) != "" {
		if s.compacted == nil {
			s.compacted = map[string]bool{}
		}
		s.compacted[sessionID] = true
	}
	return nil
}

func (s *EphemeralSessionStore) Load(_ context.Context, sessionID string) ([]Record, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	recs := s.sessions[sessionID]
	out := make([]Record, len(recs))
	copy(out, recs)
	return out, nil
}

// HasCompactedHistory reports in O(1) whether sessionID has a non-empty compaction checkpoint.
func (s *EphemeralSessionStore) HasCompactedHistory(_ context.Context, sessionID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.compacted[sessionID], nil
}
