package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

// headlessPolicyApprover fails closed for any operation that resolves to Ask
// under the active agsh policy during non-interactive headless runs.
func headlessPolicyApprover() runtime.Approver {
	return runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, reason string) (bool, error) {
		detail := strings.TrimSpace(reason)
		if detail != "" {
			return false, fmt.Errorf("blocked in headless mode (%s); allow it in .axle/agsh.json, ~/.config/axle/agsh.json, or via --shell-config", detail)
		}
		return false, fmt.Errorf("blocked in headless mode for %s; allow it in .axle/agsh.json, ~/.config/axle/agsh.json, or via --shell-config", call.Name)
	})
}

func headlessRunError(res *runtime.RunResult) error {
	if res == nil {
		return nil
	}
	switch res.StopReason {
	case "error", "cancelled", "max_steps":
		return fmt.Errorf("run stopped: %s", res.StopReason)
	case "max_tokens":
		return fmt.Errorf("run truncated: hit max_tokens limit")
	default:
		return nil
	}
}

type headlessActiveTool struct {
	Name     string
	Summary  string
	ReadOnly bool
}

type headlessROGroup struct {
	count     int
	totalMs   int64
	firstLine string
	labels    []string
}

func (g *headlessROGroup) reset() {
	g.count = 0
	g.totalMs = 0
	g.firstLine = ""
	g.labels = nil
}

// headlessTextSink formats non-interactive (-p) output with strict stdout/stderr separation:
//   - stdout always receives ONLY the final assistant answer (safe for pipes/redirection).
//   - stderr receives tiered diagnostics controlled by verbosity level:
//     0 (default): silent except errors and truncation warnings
//     1 (-v):      phase narration, grouped read-only summaries, mutating/error tools, thinking summary, usage
//     2 (-vv):     phase narration, every individual tool call with byte counts, per-step thinking summaries, usage
//     3 (-vvv):    full raw streamed [thinking], raw JSON tool args, every tool result, usage
type headlessTextSink struct {
	mu              sync.Mutex
	stdout          io.Writer
	stderr          io.Writer
	level           int
	cwd             string
	policy          agsh.PolicyEngine
	stepText        strings.Builder
	inThought       bool
	stepThought     int
	totalThought    int
	stepStarted     time.Time
	thoughtMs       int64
	currentStep     int
	activeTools     map[string]headlessActiveTool
	ro              headlessROGroup
	emittedProgress bool
	flushedFinal    bool
}

func newHeadlessTextSink(verbosity int, cwd string) *headlessTextSink {
	return newHeadlessTextSinkTo(os.Stdout, os.Stderr, verbosity, cwd)
}

func newHeadlessTextSinkTo(stdout, stderr io.Writer, verbosity int, cwd string) *headlessTextSink {
	if verbosity < 0 {
		verbosity = 0
	}
	return &headlessTextSink{
		stdout:      stdout,
		stderr:      stderr,
		level:       verbosity,
		cwd:         cwd,
		activeTools: map[string]headlessActiveTool{},
	}
}

// SetPolicyEngine attaches the active agsh policy engine so read-only grouping
// honors custom command.classify entries from .axle/agsh.json.
func (s *headlessTextSink) SetPolicyEngine(pol agsh.PolicyEngine) {
	s.mu.Lock()
	s.policy = pol
	s.mu.Unlock()
}

func (s *headlessTextSink) Emit(ev runtime.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch ev.Type {
	case runtime.EventStepStart:
		s.currentStep = ev.Step
		s.stepStarted = time.Now()
		s.stepThought = 0

	case runtime.EventThoughtDelta:
		if ev.Delta == "" {
			return
		}
		if s.stepStarted.IsZero() {
			s.stepStarted = time.Now()
		}
		s.stepThought += len(ev.Delta)
		s.totalThought += len(ev.Delta)
		if s.level >= 3 {
			s.flushROLocked()
			if !s.inThought {
				s.inThought = true
				fmt.Fprint(s.stderr, "[thinking] ")
			}
			fmt.Fprint(s.stderr, ev.Delta)
		}

	case runtime.EventTextDelta:
		if ev.Delta == "" {
			return
		}
		s.endThoughtLocked()
		s.stepText.WriteString(ev.Delta)

	case runtime.EventToolStart:
		s.endThoughtLocked()
		// Any text emitted before a tool call is intermediate narration, never final stdout.
		if s.stepText.Len() > 0 {
			narration := strings.TrimSpace(s.stepText.String())
			s.stepText.Reset()
			if narration != "" && s.level >= 1 {
				s.flushROLocked()
				fmt.Fprintf(s.stderr, "▸ %s\n", narration)
				s.emittedProgress = true
			}
		}
		if ev.ToolCall != nil {
			isRO := permission.IsReadOnlyToolCallWithEngine(s.policy, ev.ToolCall.Name, ev.ToolCall.Input)
			summary := formatHeadlessToolSummary(ev.ToolCall.Name, ev.ToolCall.Input, s.cwd)
			s.activeTools[ev.ToolCall.ID] = headlessActiveTool{
				Name:     ev.ToolCall.Name,
				Summary:  summary,
				ReadOnly: isRO,
			}
			if !isRO && s.level == 1 {
				s.flushROLocked()
			}
			if s.level >= 3 {
				fmt.Fprintf(s.stderr, "[tool] %s %s\n", ev.ToolCall.Name, truncateInline(string(ev.ToolCall.Input), 160))
			}
		}

	case runtime.EventToolEnd:
		if ev.ToolResult == nil {
			return
		}
		at, ok := s.activeTools[ev.ToolResult.ToolCallID]
		delete(s.activeTools, ev.ToolResult.ToolCallID)
		name, summary, isRO := ev.ToolResult.Name, "", false
		if ok {
			name, summary, isRO = at.Name, at.Summary, at.ReadOnly
		}
		if s.level == 0 {
			return
		}

		display := name
		if summary != "" {
			display = fmt.Sprintf("%-5s %s", name, truncateInline(summary, 96))
		}

		if ev.ToolResult.IsError {
			s.flushROLocked()
			fmt.Fprintf(s.stderr, "  ✗ %s  (%dms): %s\n", display, ev.DurationMs, truncateInline(ev.ToolResult.Content, 180))
			s.emittedProgress = true
			return
		}

		if s.level == 1 && isRO {
			line := fmt.Sprintf("  ✓ %s  (%dms)", display, ev.DurationMs)
			if s.ro.count == 0 {
				s.ro.firstLine = line
			}
			s.ro.count++
			s.ro.totalMs += ev.DurationMs
			if len(s.ro.labels) < 3 {
				s.ro.labels = append(s.ro.labels, compactHeadlessLabel(name, summary))
			}
			return
		}

		s.flushROLocked()
		if s.level >= 2 {
			fmt.Fprintf(s.stderr, "  ✓ %s  (%dms, %d bytes)\n", display, ev.DurationMs, len(ev.ToolResult.Content))
		} else {
			fmt.Fprintf(s.stderr, "  ✓ %s  (%dms)\n", display, ev.DurationMs)
		}
		s.emittedProgress = true

	case runtime.EventSubAgent:
		if ev.SubAgent == nil || s.level < 2 {
			return
		}
		sub := ev.SubAgent
		if sub.Event.Type == runtime.EventToolStart && sub.Event.ToolCall != nil {
			s.endThoughtLocked()
			s.flushROLocked()
			sum := formatHeadlessToolSummary(sub.Event.ToolCall.Name, sub.Event.ToolCall.Input, "")
			if sum != "" {
				fmt.Fprintf(s.stderr, "  ↳ [%s] %s %s\n", sub.Name, sub.Event.ToolCall.Name, truncateInline(sum, 96))
			} else {
				fmt.Fprintf(s.stderr, "  ↳ [%s] %s\n", sub.Name, sub.Event.ToolCall.Name)
			}
			s.emittedProgress = true
		}

	case runtime.EventCompactStart:
		if s.level >= 1 {
			s.endThoughtLocked()
			s.flushROLocked()
			fmt.Fprintf(s.stderr, "  ✦ compacting context: %s\n", ev.Status)
		}

	case runtime.EventError:
		s.endThoughtLocked()
		s.flushROLocked()
		fmt.Fprintf(s.stderr, "✗ %s\n", ev.Error)

	case runtime.EventRunEnd:
		s.endThoughtLocked()
		s.flushROLocked()
		if s.level >= 1 && s.level < 3 && s.totalThought > 0 {
			fmt.Fprintf(s.stderr, "· thinking %s (%d chars)\n", formatDurationBrief(s.thoughtMs), s.totalThought)
			s.emittedProgress = true
		}
		hasFinal := s.stepText.Len() > 0 && !s.flushedFinal
		if s.level >= 1 && s.emittedProgress && hasFinal {
			fmt.Fprintln(s.stderr)
		}
		s.flushFinalStdoutLocked()
		if ev.StopReason == "max_tokens" {
			fmt.Fprintln(s.stderr, "⚠ output truncated (hit max_tokens limit)")
		}
		if s.level >= 1 && ev.Usage != nil && ev.Usage.Total() > 0 {
			if hasFinal {
				fmt.Fprintln(s.stderr)
			}
			fmt.Fprintf(s.stderr, "· in %d", ev.Usage.InputTokens)
			if ev.Usage.CacheReadTokens > 0 {
				fmt.Fprintf(s.stderr, " (cache %d)", ev.Usage.CacheReadTokens)
			}
			fmt.Fprintf(s.stderr, " · out %d · %d step(s) · %.1fs\n",
				ev.Usage.OutputTokens, ev.Step, float64(ev.DurationMs)/1000)
		}
	}
}

// Flush ensures any buffered final text or read-only summary is emitted if the run ended abnormally.
func (s *headlessTextSink) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endThoughtLocked()
	s.flushROLocked()
	s.flushFinalStdoutLocked()
}

func (s *headlessTextSink) endThoughtLocked() {
	if s.stepThought > 0 {
		elapsed := time.Since(s.stepStarted).Milliseconds()
		s.thoughtMs += elapsed
		if s.level == 2 {
			s.flushROLocked()
			stepLabel := ""
			if s.currentStep > 0 {
				stepLabel = fmt.Sprintf("step %d · ", s.currentStep)
			}
			fmt.Fprintf(s.stderr, "  · thinking (%s%s · %d chars)\n", stepLabel, formatDurationBrief(elapsed), s.stepThought)
		}
		s.stepThought = 0
	}
	if s.inThought {
		s.inThought = false
		fmt.Fprintln(s.stderr)
	}
}

func (s *headlessTextSink) flushROLocked() {
	if s.ro.count == 0 {
		return
	}
	if s.ro.count == 1 && s.ro.firstLine != "" {
		fmt.Fprintln(s.stderr, s.ro.firstLine)
	} else {
		preview := strings.Join(s.ro.labels, ", ")
		if s.ro.count > len(s.ro.labels) && len(s.ro.labels) > 0 {
			preview += fmt.Sprintf(" +%d", s.ro.count-len(s.ro.labels))
		}
		if preview != "" {
			fmt.Fprintf(s.stderr, "  ✓ explored %d items: %s  (%dms)\n", s.ro.count, preview, s.ro.totalMs)
		} else {
			fmt.Fprintf(s.stderr, "  ✓ explored %d items  (%dms)\n", s.ro.count, s.ro.totalMs)
		}
	}
	s.emittedProgress = true
	s.ro.reset()
}

func (s *headlessTextSink) flushFinalStdoutLocked() {
	if s.flushedFinal || s.stepText.Len() == 0 {
		return
	}
	text := s.stepText.String()
	s.stepText.Reset()
	s.flushedFinal = true
	fmt.Fprint(s.stdout, text)
	if !strings.HasSuffix(text, "\n") {
		fmt.Fprint(s.stdout, "\n")
	}
}

func formatDurationBrief(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}

func formatHeadlessToolSummary(name string, rawInput json.RawMessage, cwd string) string {
	var m map[string]any
	if len(rawInput) == 0 || json.Unmarshal(rawInput, &m) != nil || len(m) == 0 {
		return ""
	}
	str := func(k string) string {
		if v, ok := m[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	num := func(k string) int {
		if v, ok := m[k].(float64); ok {
			return int(v)
		}
		return 0
	}
	relPath := func(p string) string {
		if p == "" {
			return ""
		}
		if cwd != "" && filepath.IsAbs(p) {
			if rel, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}
		return p
	}

	switch name {
	case "bash":
		return stripHeadlessCD(str("command"), cwd)
	case "read":
		p := relPath(str("path"))
		off, lim := num("offset"), num("limit")
		if off > 0 && lim > 0 {
			return fmt.Sprintf("%s:%d-%d", p, off, off+lim-1)
		}
		if off > 0 {
			return fmt.Sprintf("%s:%d+", p, off)
		}
		return p
	case "edit", "write":
		return relPath(str("path"))
	case "glob":
		pat, p := str("pattern"), relPath(str("path"))
		if pat != "" && p != "" && p != "." {
			return fmt.Sprintf("%s in %s", pat, p)
		}
		if pat != "" {
			return pat
		}
		return p
	case "grep":
		pat, p := str("pattern"), relPath(str("path"))
		if p != "" && p != "." {
			return fmt.Sprintf("%q in %s", pat, p)
		}
		return fmt.Sprintf("%q", pat)
	case "load_skill":
		n, p := str("name"), str("path")
		if p != "" && p != "SKILL.md" {
			return fmt.Sprintf("%s (%s)", n, p)
		}
		return n
	case "recall_history":
		if id := str("record_id"); id != "" {
			return "#" + id
		}
		if q := str("query"); q != "" {
			return fmt.Sprintf("%q", q)
		}
		return "timeline"
	case "mcp_read_resource":
		return fmt.Sprintf("%s %s", str("server"), str("uri"))
	case "mcp_get_prompt":
		return fmt.Sprintf("%s/%s", str("server"), str("name"))
	case "mcp_list_resources", "mcp_list_prompts":
		return ""
	default:
		if strings.Contains(name, "__") {
			return formatCompactKVArgs(m)
		}
		return truncateInline(string(rawInput), 80)
	}
}

func formatCompactKVArgs(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Deterministic order.
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	parts := make([]string, 0, min(len(keys), 3))
	for i, k := range keys {
		if i >= 3 {
			parts = append(parts, fmt.Sprintf("+%d", len(keys)-3))
			break
		}
		var val string
		switch v := m[k].(type) {
		case string:
			val = fmt.Sprintf("%q", truncateInline(v, 28))
		default:
			b, _ := json.Marshal(v)
			val = truncateInline(string(b), 28)
		}
		parts = append(parts, k+"="+val)
	}
	return strings.Join(parts, " ")
}

func stripHeadlessCD(cmd, cwd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || cwd == "" || !strings.HasPrefix(cmd, "cd ") {
		return cmd
	}
	cleanCwd := filepath.Clean(cwd)
	rest := strings.TrimSpace(strings.TrimPrefix(cmd, "cd "))
	for _, c := range []string{cleanCwd, `"` + cleanCwd + `"`, `'` + cleanCwd + `'`} {
		if !strings.HasPrefix(rest, c) {
			continue
		}
		after := strings.TrimSpace(rest[len(c):])
		if strings.HasPrefix(after, "&&") {
			if stripped := strings.TrimSpace(after[2:]); stripped != "" {
				return stripped
			}
		} else if strings.HasPrefix(after, ";") {
			if stripped := strings.TrimSpace(after[1:]); stripped != "" {
				return stripped
			}
		}
	}
	return cmd
}

func compactHeadlessLabel(name, summary string) string {
	if summary == "" {
		return name
	}
	if name == "bash" {
		s := summary
		for _, sep := range []string{"&&", ";", "|"} {
			if idx := strings.Index(s, sep); idx > 0 {
				s = strings.TrimSpace(s[:idx])
			}
		}
		out := truncateInline(s, 26)
		out = strings.TrimRight(out, `\`)
		if strings.Count(out, `"`)%2 == 1 {
			out = strings.ReplaceAll(out, `"`, "")
		}
		return strings.TrimSpace(out)
	}
	return name + " " + truncateInline(summary, 24)
}

type headlessJSONSink struct {
	mu          sync.Mutex
	w           io.Writer
	omitSession bool
	pending     *runtime.Event
	buf         strings.Builder
}

func newHeadlessJSONSink(w io.Writer, omitSession bool) *headlessJSONSink {
	return &headlessJSONSink{w: w, omitSession: omitSession}
}

func (s *headlessJSONSink) Emit(ev runtime.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.omitSession {
		ev.SessionID = ""
	}
	if ev.Type == runtime.EventTextDelta || ev.Type == runtime.EventThoughtDelta {
		if s.pending != nil && (s.pending.Type != ev.Type || s.pending.Step != ev.Step) {
			s.flushLocked()
		}
		if s.pending == nil {
			cp := ev
			s.pending = &cp
			s.buf.Reset()
		}
		s.buf.WriteString(ev.Delta)
		return
	}
	s.flushLocked()
	s.writeLocked(ev)
}

func (s *headlessJSONSink) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
}

func (s *headlessJSONSink) flushLocked() {
	if s.pending == nil {
		return
	}
	ev := *s.pending
	ev.Delta = s.buf.String()
	s.pending = nil
	s.buf.Reset()
	s.writeLocked(ev)
}

func (s *headlessJSONSink) writeLocked(ev runtime.Event) {
	b, _ := json.Marshal(ev)
	_, _ = s.w.Write(append(b, '\n'))
}

func truncateInline(s string, maxCells int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxCells <= 4 || ansi.StringWidth(s) <= maxCells {
		return s
	}
	return ansi.Truncate(s, maxCells, "…")
}
