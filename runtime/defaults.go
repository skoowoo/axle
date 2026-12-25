package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const DefaultBaseInstructions = `You are a concise, capable autonomous agent.

Core principles:
- Clarify genuinely ambiguous requests before acting, especially before high-impact or irreversible actions.
- Keep scope minimal: fulfill the user's request directly without unrequested side effects or scope creep.
- Narrate briefly: before your first tool call and when shifting between major phases, write one concise sentence telling the user what you are doing next.
- Work efficiently: avoid repeating already-gathered lookups, focus on high-impact results, and conclude crisply without exhausting output limits.
- Respect rejections immediately: if an action is denied or the user gives corrective feedback, stop that approach and follow their guidance instead of working around it.`

func workspaceDisciplineForTools(tools []ToolSpec) string {
	var hasRead, hasGlob, hasGrep, hasEdit, hasWrite, hasBash, hasAskUser bool
	for _, t := range tools {
		switch t.Name {
		case "read":
			hasRead = true
		case "glob":
			hasGlob = true
		case "grep":
			hasGrep = true
		case "edit":
			hasEdit = true
		case "write":
			hasWrite = true
		case "bash":
			hasBash = true
		case "ask_user":
			hasAskUser = true
		}
	}
	var rules []string
	var exploreTools []string
	if hasGlob {
		exploreTools = append(exploreTools, "glob")
	}
	if hasGrep {
		exploreTools = append(exploreTools, "grep")
	}
	if hasRead {
		exploreTools = append(exploreTools, "read")
	}
	if len(exploreTools) > 0 {
		line := "- Explore files with " + strings.Join(exploreTools, ", ")
		if hasBash {
			line += " rather than shelling out to ls, find, cat, head, tail, sed, or grep"
		}
		line += "; batch independent read-only calls in parallel."
		rules = append(rules, line)
	}
	if hasEdit && hasWrite {
		rules = append(rules, "- Make complete, surgical edits: put all changes to the same file into a single edit call with exact, unique old_text; use write only for new files or full rewrites.")
	} else if hasEdit {
		rules = append(rules, "- Make complete, surgical edits: put all changes to the same file into a single edit call with exact, unique old_text.")
	}
	if hasBash {
		rules = append(rules, "- Use bash only for commands with no dedicated tool (scripts, builds, tests, git, or system utilities); run commands directly in the working directory without redundant \"cd <cwd> &&\" prefixes.")
	}
	if hasAskUser {
		rules = append(rules, "- Use ask_user to present structured choices when clarification or confirmation is needed.")
	}
	if len(rules) == 0 {
		return ""
	}
	return "<workspace_discipline>\n" + strings.Join(rules, "\n") + "\n</workspace_discipline>"
}

func hasToolNamed(tools []ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// Join concatenates non-empty sections in canonical cache-stability order.
func (ps PromptSections) Join() string {
	var parts []string
	for _, p := range []string{ps.Instructions, ps.Discipline, ps.Environment, ps.Project, ps.Skills} {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n")
}

// DefaultPromptSections builds the individual static prompt sections from PromptState.
// Custom PromptComposers can call this, override or clear any single section, and call Join().
func DefaultPromptSections(s PromptState) PromptSections {
	var sec PromptSections
	sec.Instructions = strings.TrimSpace(s.Instructions)
	sec.Discipline = workspaceDisciplineForTools(s.Tools)

	if s.Cwd != "" || len(s.ExtraAllowedDirs) > 0 {
		var sb strings.Builder
		sb.WriteString("<environment>")
		if s.Cwd != "" {
			fmt.Fprintf(&sb, "\nWorking directory: %s", s.Cwd)
		}
		if len(s.ExtraAllowedDirs) > 0 {
			fmt.Fprintf(&sb, "\nAdditional allowed directories: %s", strings.Join(s.ExtraAllowedDirs, ", "))
		}
		if mode := strings.TrimSpace(s.PermissionMode); mode != "" {
			switch mode {
			case "readonly":
				sb.WriteString("\nPermission mode: readonly (only read-only operations are permitted; mutating actions are blocked — do not attempt them)")
			case "agsh":
				sb.WriteString("\nPermission mode: agsh (autonomous within configured agsh path/command/env/sandbox boundaries; out-of-policy operations are denied)")
			case "safe":
				sb.WriteString("\nPermission mode: safe (read-only operations run automatically; mutating actions require approval)")
			default:
				fmt.Fprintf(&sb, "\nPermission mode: %s", mode)
			}
		}
		sb.WriteString("\n</environment>")
		sec.Environment = sb.String()
	}

	sec.Project = strings.TrimSpace(s.ProjectContext)

	if len(s.Skills) > 0 {
		useLoadSkill := hasToolNamed(s.Tools, "load_skill")
		var sb strings.Builder
		sb.WriteString("<available_skills>\n")
		if useLoadSkill {
			sb.WriteString("Call load_skill with the skill name on demand when a task matches:\n")
		} else {
			sb.WriteString("Read a skill's SKILL.md on demand when a task matches:\n")
		}
		for _, sk := range s.Skills {
			sb.WriteString("<skill>\n")
			fmt.Fprintf(&sb, "<name>%s</name>\n", escapeXMLInline(sk.Name))
			fmt.Fprintf(&sb, "<description>%s</description>\n", escapeXMLInline(sk.Description))
			if sk.Compatibility != "" {
				fmt.Fprintf(&sb, "<compatibility>%s</compatibility>\n", escapeXMLInline(sk.Compatibility))
			}
			if !useLoadSkill && sk.Path != "" {
				fmt.Fprintf(&sb, "<location>%s</location>\n", escapeXMLInline(sk.Path))
			}
			sb.WriteString("</skill>\n")
		}
		sb.WriteString("</available_skills>")
		sec.Skills = sb.String()
	}

	return sec
}

func escapeXMLInline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

// DefaultPromptComposer is a pure function assembling a cache-friendly SystemPrompt.
// All session-stable sections live in StaticPrefix; per-turn dynamic reminders are
// attached separately as ephemeral tail messages to keep both SystemPrompt and history cached.
func DefaultPromptComposer(_ context.Context, s PromptState) (SystemPrompt, error) {
	return SystemPrompt{
		StaticPrefix: DefaultPromptSections(s).Join(),
	}, nil
}

// DefaultProjectContext reads AGENTS.md or CLAUDE.md from cwd when present.
func DefaultProjectContext(_ context.Context, cwd string) string {
	return loadProjectContext(cwd)
}

func DefaultHistoryView(_ context.Context, records []Record) ([]Message, error) {
	lastCompact := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Kind == RecordCompact {
			lastCompact = i
			break
		}
	}

	var out []Message
	emit := func(r Record) {
		switch r.Kind {
		case RecordCompact:
			if strings.TrimSpace(r.Summary) != "" {
				out = append(out, Message{
					Role:      RoleUser,
					Blocks:    []ContentBlock{TextBlock("[Conversation summary]\n" + r.Summary)},
					CreatedAt: r.CreatedAt,
				})
			}
		case RecordMessage:
			if r.Message != nil {
				out = append(out, *r.Message)
			}
		}
	}

	if lastCompact < 0 {
		for _, r := range records {
			emit(r)
		}
		return sanitizeHistory(out), nil
	}

	emit(records[lastCompact])
	keepFrom := lastCompact + 1
	if id := records[lastCompact].KeepFrom; id != "" {
		for i, r := range records {
			if r.ID == id {
				keepFrom = i
				break
			}
		}
	}
	for i := keepFrom; i < len(records); i++ {
		if i == lastCompact {
			continue
		}
		emit(records[i])
	}
	return sanitizeHistory(out), nil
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

func estimateTextTokens(s string) int {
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
		tokens += estimateTextTokens(t.Name) + estimateTextTokens(t.Description) + len(t.InputSchema)/4 + 16
	}
	return tokens
}

func DefaultTokenEstimator(sys SystemPrompt, msgs []Message, last Usage) int {
	tokens := estimateTextTokens(sys.StaticPrefix) + estimateTextTokens(sys.DynamicSuffix)
	for _, m := range msgs {
		for _, b := range m.Blocks {
			tokens += estimateTextTokens(b.Text) + estimateTextTokens(b.Thought)
			if b.ToolCall != nil {
				tokens += estimateTextTokens(b.ToolCall.Name) + len(b.ToolCall.Input)/4 + 8
			}
			if b.ToolResult != nil {
				if len(b.ToolResult.Blocks) > 0 {
					for _, tb := range b.ToolResult.Blocks {
						tokens += estimateTextTokens(tb.Text)
						if tb.Type == BlockImage {
							tokens += 1000
						}
					}
				} else {
					tokens += estimateTextTokens(b.ToolResult.Content)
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

func loadProjectContext(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		data, err := os.ReadFile(filepath.Join(cwd, name))
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			continue
		}
		return "<project_context file=\"" + name + "\">\n" + text + "\n</project_context>"
	}
	return ""
}

func DefaultPermissionPolicy(_ context.Context, call ToolCall, spec ToolSpec) (PermissionVerdict, error) {
	if spec.ReadOnly {
		return PermissionVerdict{Decision: PermissionAllow}, nil
	}
	return PermissionVerdict{Decision: PermissionAsk, Reason: "requires approval for tool " + call.Name}, nil
}

func DefaultRetryPolicy(attempt int, err error) RetryDecision {
	if attempt >= 3 || err == nil || !retryableError(err) {
		return RetryDecision{}
	}
	return RetryDecision{Retry: true, Delay: 400 * time.Millisecond * time.Duration(1<<attempt)}
}

func retryableError(err error) bool {
	var r interface{ Retryable() bool }
	if errors.As(err, &r) {
		return r.Retryable()
	}
	var ne net.Error
	return errors.As(err, &ne) && (ne.Timeout() || ne.Temporary())
}

const defaultMaxToolOutputChars = 32 * 1024

func DefaultOutputTruncator(_ string, output string) string {
	if len(output) <= defaultMaxToolOutputChars {
		return output
	}
	head := defaultMaxToolOutputChars * 2 / 3
	tail := defaultMaxToolOutputChars / 3
	dropped := len(output) - head - tail
	return output[:head] + fmt.Sprintf("\n\n... [%d bytes truncated] ...\n\n", dropped) + output[len(output)-tail:]
}

type memorySessionStore struct {
	mu       sync.RWMutex
	sessions map[string][]Record
}

func newMemorySessionStore() *memorySessionStore {
	return &memorySessionStore{sessions: map[string][]Record{}}
}

func (m *memorySessionStore) OpenOrCreate(_ context.Context, sessionID string, _ SessionMeta) (string, error) {
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[sessionID]; !ok {
		m.sessions[sessionID] = nil
	}
	return sessionID, nil
}

func (m *memorySessionStore) Append(_ context.Context, sessionID string, rec Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[sessionID] = append(m.sessions[sessionID], rec)
	return nil
}

func (m *memorySessionStore) Load(_ context.Context, sessionID string) ([]Record, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	recs := m.sessions[sessionID]
	out := make([]Record, len(recs))
	copy(out, recs)
	return out, nil
}
