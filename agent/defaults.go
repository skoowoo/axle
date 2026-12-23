package agent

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

	"github.com/google/uuid"
)

const DefaultBaseInstructions = `You are a concise, capable autonomous agent.`

const DefaultWorkspaceDiscipline = `Working discipline:
- Explore with glob, grep, and read (never shell out to ls, find, cat, head, tail, sed, or grep); batch independent read-only calls in parallel.
- Make complete, surgical edits: put all changes to the same file (including required imports) into a single edit call with exact, unique old_text; use write only for new files or full rewrites.
- Fix root causes directly once clear from source and existing tests—do not create throwaway probe scripts when the bug is already evident; verify with the real test suite via bash.
- Use bash only for builds, tests, git, or commands with no dedicated tool.`

func hasWorkspaceTool(tools []ToolSpec) bool {
	for _, t := range tools {
		switch t.Name {
		case "read", "edit", "write", "glob", "grep", "bash":
			return true
		}
	}
	return false
}

// DefaultPromptComposer is a pure function assembling a cache-friendly two-zone SystemPrompt.
// Callers can wrap it inside a custom PromptComposer to extend rather than rewrite defaults.
func DefaultPromptComposer(_ context.Context, s PromptState) (SystemPrompt, error) {
	var staticParts []string
	if !s.ReplaceBase {
		if strings.TrimSpace(s.BaseInstructions) != "" {
			staticParts = append(staticParts, strings.TrimSpace(s.BaseInstructions))
		}
		if hasWorkspaceTool(s.Tools) {
			staticParts = append(staticParts, DefaultWorkspaceDiscipline)
		}
	}
	if strings.TrimSpace(s.ProjectContext) != "" {
		staticParts = append(staticParts, strings.TrimSpace(s.ProjectContext))
	}
	if len(s.Skills) > 0 {
		var sb strings.Builder
		sb.WriteString("<skills>\nAvailable skills (read their SKILL.md on demand when a task matches):\n")
		for _, sk := range s.Skills {
			fmt.Fprintf(&sb, "- %s (%s): %s\n", sk.Name, sk.Path, sk.Description)
		}
		sb.WriteString("</skills>")
		staticParts = append(staticParts, sb.String())
	}

	var dynamicParts []string
	if s.Cwd != "" {
		var sb strings.Builder
		fmt.Fprintf(&sb, "Working directory: %s", s.Cwd)
		if len(s.ExtraAllowedDirs) > 0 {
			fmt.Fprintf(&sb, "\nAdditional allowed directories: %s", strings.Join(s.ExtraAllowedDirs, ", "))
		}
		dynamicParts = append(dynamicParts, sb.String())
	}
	if strings.TrimSpace(s.HostInstructions) != "" {
		dynamicParts = append(dynamicParts, strings.TrimSpace(s.HostInstructions))
	}

	return SystemPrompt{
		StaticPrefix:  strings.Join(staticParts, "\n\n"),
		DynamicSuffix: strings.Join(dynamicParts, "\n\n"),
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
		return out, nil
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
	return out, nil
}

func DefaultTokenEstimator(sys SystemPrompt, msgs []Message, last Usage) int {
	chars := len(sys.StaticPrefix) + len(sys.DynamicSuffix)
	for _, m := range msgs {
		for _, b := range m.Blocks {
			chars += len(b.Text) + len(b.Thought)
			if b.ToolCall != nil {
				chars += len(b.ToolCall.Name) + len(b.ToolCall.Input)
			}
			if b.ToolResult != nil {
				chars += len(b.ToolResult.Content)
			}
			if b.Type == BlockImage {
				chars += 4000
			}
		}
	}
	heuristic := chars / 4
	if last.InputTokens > heuristic {
		return last.InputTokens
	}
	return heuristic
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
