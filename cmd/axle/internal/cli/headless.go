package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

// headlessPolicyApprover fails closed for any operation that resolves to Ask
// under the active policy during non-interactive headless runs.
func headlessPolicyApprover() runtime.Approver {
	return runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, reason string) (bool, error) {
		detail := strings.TrimSpace(reason)
		if detail != "" {
			return false, fmt.Errorf("blocked in headless mode (%s); pass --permission-mode permissive, or allow it in .axle/agsh.json, ~/.config/axle/agsh.json, or via --shell-config", detail)
		}
		return false, fmt.Errorf("blocked in headless mode for %s; pass --permission-mode permissive, or allow it in .axle/agsh.json, ~/.config/axle/agsh.json, or via --shell-config", call.Name)
	})
}

func headlessRunError(res *runtime.RunResult) error {
	if res == nil {
		return nil
	}
	switch res.StopReason {
	case "", runtime.StopEndTurn:
		return nil
	case runtime.StopMaxTokens:
		return fmt.Errorf("run truncated: hit max_tokens limit")
	default:
		return fmt.Errorf("run stopped: %s", res.StopReason)
	}
}

// resolveHeadlessPrompt combines -p / positional args / piped stdin cleanly:
//   - "git diff | axle -p 'Review this'" appends piped stdin after the -p instruction.
//   - "echo 'hi' | axle" or "echo 'hi' | axle -p -" uses stdin directly as the prompt.
//   - Subprocesses with stdin=/dev/null read empty stdin immediately without blocking.
func resolveHeadlessPrompt(promptFlag string, flagChanged bool, args []string, stdin io.Reader, stdinIsTTY bool) (string, error) {
	promptText := strings.TrimSpace(promptFlag)
	if !flagChanged && promptText == "" && len(args) > 0 {
		promptText = strings.TrimSpace(strings.Join(args, " "))
	}
	if !stdinIsTTY && stdin != nil {
		b, err := io.ReadAll(stdin)
		if err != nil {
			return "", err
		}
		stdinText := strings.TrimSpace(string(b))
		switch {
		case promptText == "" || promptText == "-":
			promptText = stdinText
		case stdinText != "":
			promptText = promptText + "\n\n" + stdinText
		}
	} else if promptText == "-" {
		promptText = ""
	}
	return promptText, nil
}

// loadOutputSchema loads a JSON Schema from either an inline JSON object string
// or a file path (with optional leading '@'), validating and resolving it up front.
func loadOutputSchema(raw string) (json.RawMessage, *jsonschema.Resolved, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil, nil
	}
	var data []byte
	if strings.HasPrefix(raw, "{") {
		data = []byte(raw)
	} else {
		path := strings.TrimPrefix(raw, "@")
		abs, err := normalizeCLIPath(path)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid --output-schema %q: %w", raw, err)
		}
		b, err := os.ReadFile(abs)
		if err != nil {
			return nil, nil, fmt.Errorf("read --output-schema %q: %w", raw, err)
		}
		data = bytesTrimSpace(b)
	}
	var sch jsonschema.Schema
	if err := json.Unmarshal(data, &sch); err != nil {
		return nil, nil, fmt.Errorf("invalid --output-schema JSON: %w", err)
	}
	resolved, err := sch.Resolve(nil)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid --output-schema: %w", err)
	}
	return json.RawMessage(data), resolved, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func runHeadlessWithSchema(
	ctx context.Context,
	ag *runtime.Agent,
	in runtime.RunInput,
	schemaBytes json.RawMessage,
	resolved *jsonschema.Resolved,
) (*runtime.TypedResult[json.RawMessage], error) {
	in.ResponseFormat = &runtime.ResponseFormat{
		Name:   "output",
		Schema: schemaBytes,
		Strict: true,
	}
	var opts []runtime.TypedOption[json.RawMessage]
	if resolved != nil {
		opts = append(opts, runtime.WithTypedValidator(func(raw json.RawMessage) error {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			return resolved.Validate(v)
		}))
	}
	return runtime.RunTyped[json.RawMessage](ctx, ag, in, opts...)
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
	suppressStdout  bool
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

// SetSuppressStdout prevents the sink from writing final text to stdout (used when
// --output-schema validates and prints the structured JSON payload separately).
func (s *headlessTextSink) SetSuppressStdout(suppress bool) {
	s.mu.Lock()
	s.suppressStdout = suppress
	s.mu.Unlock()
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
			summary := tui.FormatToolSummary(ev.ToolCall.Name, ev.ToolCall.Input, s.cwd)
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
			sum := tui.FormatToolSummary(sub.Event.ToolCall.Name, sub.Event.ToolCall.Input, "")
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

	case runtime.EventStatus:
		if s.level >= 1 && strings.TrimSpace(ev.Status) != "" {
			s.endThoughtLocked()
			s.flushROLocked()
			fmt.Fprintf(s.stderr, "  · %s\n", strings.TrimSpace(ev.Status))
			s.emittedProgress = true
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
	if s.suppressStdout {
		return
	}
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

func compactHeadlessLabel(name, summary string) string {
	if summary == "" {
		return name
	}
	if name == "bash" {
		return tui.CompactBashLabel(summary)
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
