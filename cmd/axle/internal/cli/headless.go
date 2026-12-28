package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/skoowoo/axle/cmd/axle/internal/tui"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/runtime"
)

// headlessPolicyApprover fails closed for any operation that resolves to Ask
// under the active policy during non-interactive headless runs.
func headlessPolicyApprover() runtime.Approver {
	const hint = "pass --permission-mode permissive, or allow it in .axle/agsh.json, ~/.config/axle/agsh.json, or via --shell-config"
	return runtime.ApproverFunc(func(_ context.Context, call runtime.ToolCall, reason string) (bool, error) {
		detail := strings.TrimSpace(reason)
		if detail != "" {
			return false, permissionError(fmt.Sprintf("blocked in headless mode (%s)", detail), hint)
		}
		return false, permissionError(fmt.Sprintf("blocked in headless mode for %s", call.Name), hint)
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
		return &CLIError{
			Kind:     ErrKindTruncated,
			Message:  "run truncated: hit max_tokens limit",
			ExitCode: ExitRuntime,
		}
	case runtime.StopMaxDuration:
		return &CLIError{
			Kind:        ErrKindTimeout,
			Message:     "run stopped: max_duration",
			IsRetryable: true,
			ExitCode:    ExitTimeout,
		}
	case runtime.StopCancelled:
		return &CLIError{
			Kind:     ErrKindCancelled,
			Message:  "run stopped: cancelled",
			ExitCode: ExitInterrupted,
		}
	case runtime.StopError:
		return &CLIError{
			Kind:     runtime.ErrKindUnknown,
			Message:  "run stopped: error",
			ExitCode: ExitRuntime,
		}
	default:
		return &CLIError{
			Kind:     ErrKindStopCondition,
			Message:  fmt.Sprintf("run stopped: %s", res.StopReason),
			ExitCode: ExitRuntime,
		}
	}
}

func classifySchemaRunError(typed *runtime.TypedResult[json.RawMessage], err error) *CLIError {
	if err == nil {
		if typed != nil {
			if rerr := headlessRunError(typed.Result); rerr != nil {
				return classifyCLIError(rerr)
			}
		}
		return nil
	}
	if typed != nil && typed.Result != nil && typed.Result.StopReason != "" && typed.Result.StopReason != runtime.StopEndTurn {
		if rerr := headlessRunError(typed.Result); rerr != nil {
			return classifyCLIError(rerr)
		}
	}
	if strings.Contains(err.Error(), "structured output failed") {
		return schemaError(err.Error(), err)
	}
	return classifyCLIError(err)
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
			return nil, nil, usageError(fmt.Sprintf("invalid --output-schema %q: %v", raw, err), "")
		}
		b, err := os.ReadFile(abs)
		if err != nil {
			return nil, nil, usageError(fmt.Sprintf("read --output-schema %q: %v", raw, err), "")
		}
		data = bytesTrimSpace(b)
	}
	var sch jsonschema.Schema
	if err := json.Unmarshal(data, &sch); err != nil {
		return nil, nil, usageError(fmt.Sprintf("invalid --output-schema JSON: %v", err), "")
	}
	resolved, err := sch.Resolve(nil)
	if err != nil {
		return nil, nil, usageError(fmt.Sprintf("invalid --output-schema: %v", err), "")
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
//   - stdout always receives ONLY the final assistant answer (rendered Markdown on TTY,
//     pure UTF-8 Markdown with zero ANSI escapes when piped/non-TTY).
//   - stderr receives tiered diagnostics controlled by verbosity level:
//     0 (default): silent (errors are reported once by the unified CLI error handler)
//     1 (-v):      phase narration, grouped read-only summaries, mutating/error tools, thinking summary, usage
//     2 (-vv):     phase narration, every individual tool call with byte counts, per-step thinking summaries, usage
//     3 (-vvv):    full raw streamed [thinking], raw JSON tool args, every tool result, usage
type headlessTextSink struct {
	mu              sync.Mutex
	stdout          io.Writer
	stderr          io.Writer
	level           int
	cwd             string
	styledStdout    bool
	width           int
	policy          *permission.Engine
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
	pendingErrors   []string
}

func newHeadlessTextSink(verbosity int, cwd string) *headlessTextSink {
	return newHeadlessTextSinkTo(os.Stdout, os.Stderr, verbosity, cwd)
}

func newHeadlessTextSinkTo(stdout, stderr io.Writer, verbosity int, cwd string) *headlessTextSink {
	if verbosity < 0 {
		verbosity = 0
	}
	return &headlessTextSink{
		stdout:       stdout,
		stderr:       stderr,
		level:        verbosity,
		cwd:          cwd,
		styledStdout: shouldStyleWriter(stdout),
		width:        writerContentWidth(stdout),
		activeTools:  map[string]headlessActiveTool{},
	}
}

// SetStyledStdout overrides TTY Markdown rendering detection (useful for testing).
func (s *headlessTextSink) SetStyledStdout(styled bool, width int) {
	s.mu.Lock()
	s.styledStdout = styled
	if width > 0 {
		s.width = width
	}
	s.mu.Unlock()
}

// SetSuppressStdout prevents the sink from writing final text to stdout (used when
// --output-schema validates and prints the structured JSON payload separately, or
// when --format json uses stderr-only -v progress).
func (s *headlessTextSink) SetSuppressStdout(suppress bool) {
	s.mu.Lock()
	s.suppressStdout = suppress
	s.mu.Unlock()
}

// SetPolicyEngine attaches the active permission engine so read-only grouping
// honors custom command.classify entries from .axle/agsh.json.
func (s *headlessTextSink) SetPolicyEngine(pol *permission.Engine) {
	s.mu.Lock()
	s.policy = pol
	s.mu.Unlock()
}

func (s *headlessTextSink) SetCwd(cwd string) {
	s.mu.Lock()
	s.cwd = cwd
	s.mu.Unlock()
}

func (s *headlessTextSink) Emit(ev runtime.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch ev.Type {
	case runtime.EventStepStart:
		s.flushPendingErrorsLocked()
		s.currentStep = ev.Step
		s.stepStarted = time.Now()
		s.stepThought = 0
		if s.level >= 3 && ev.Step > 1 {
			s.endThoughtLocked()
			s.flushROLocked()
			fmt.Fprintf(s.stderr, "[step %d]\n", ev.Step)
		}

	case runtime.EventThoughtDelta:
		if ev.Delta == "" {
			return
		}
		s.flushPendingErrorsLocked()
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
		s.flushPendingErrorsLocked()
		s.endThoughtLocked()
		s.stepText.WriteString(ev.Delta)

	case runtime.EventToolStart:
		s.flushPendingErrorsLocked()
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

	case runtime.EventCompactEnd:
		s.flushPendingErrorsLocked()

	case runtime.EventStatus:
		s.flushPendingErrorsLocked()
		if s.level >= 1 && strings.TrimSpace(ev.Status) != "" {
			s.endThoughtLocked()
			s.flushROLocked()
			fmt.Fprintf(s.stderr, "  · %s\n", strings.TrimSpace(ev.Status))
			s.emittedProgress = true
		}

	case runtime.EventError:
		// Buffer until we know whether this error is terminal (StopError, printed once by
		// the unified CLI error handler) or non-fatal (e.g. compact failed while the run continues).
		s.endThoughtLocked()
		s.flushROLocked()
		if msg := strings.TrimSpace(ev.Error); msg != "" {
			s.pendingErrors = append(s.pendingErrors, msg)
		}

	case runtime.EventRunEnd:
		s.endThoughtLocked()
		s.flushROLocked()
		if ev.StopReason == runtime.StopError {
			s.pendingErrors = nil
		} else {
			s.flushPendingErrorsLocked()
		}
		if s.level >= 1 && s.level < 3 && s.totalThought > 0 {
			fmt.Fprintf(s.stderr, "· thinking %s (%d chars)\n", formatDurationBrief(s.thoughtMs), s.totalThought)
			s.emittedProgress = true
		}
		shouldEmitStdout := ev.StopReason == "" || ev.StopReason == runtime.StopEndTurn || ev.StopReason == runtime.StopMaxTokens
		hasFinal := shouldEmitStdout && s.stepText.Len() > 0 && !s.flushedFinal && !s.suppressStdout
		if s.level >= 1 && s.emittedProgress && hasFinal {
			fmt.Fprintln(s.stderr)
		}
		if shouldEmitStdout {
			s.flushFinalStdoutLocked()
		} else {
			// Discard partial narration/text when a run terminates abnormally.
			s.stepText.Reset()
		}
		if s.level >= 1 && ev.Usage != nil && ev.Usage.Total() > 0 {
			if hasFinal {
				fmt.Fprintln(s.stderr)
			}
			fmt.Fprintf(s.stderr, "· in %s", formatHeadlessTokens(ev.Usage.InputTokens))
			if ev.Usage.CacheReadTokens > 0 {
				if ev.Usage.InputTokens >= 10_000 {
					pct := float64(ev.Usage.CacheReadTokens) * 100 / float64(ev.Usage.InputTokens)
					fmt.Fprintf(s.stderr, " (cache %s, %.0f%%)", formatHeadlessTokens(ev.Usage.CacheReadTokens), pct)
				} else {
					fmt.Fprintf(s.stderr, " (cache %s)", formatHeadlessTokens(ev.Usage.CacheReadTokens))
				}
			}
			fmt.Fprintf(s.stderr, " · out %s · %d step(s) · %s\n",
				formatHeadlessTokens(ev.Usage.OutputTokens), ev.Step, formatHeadlessDuration(ev.DurationMs))
		}
	}
}

func (s *headlessTextSink) flushPendingErrorsLocked() {
	if len(s.pendingErrors) == 0 {
		return
	}
	s.endThoughtLocked()
	s.flushROLocked()
	for _, msg := range s.pendingErrors {
		fmt.Fprintf(s.stderr, "warning: %s\n", msg)
	}
	s.pendingErrors = nil
	s.emittedProgress = true
}

// Flush closes any pending stderr progress lines without leaking incomplete step text to stdout.
func (s *headlessTextSink) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endThoughtLocked()
	s.flushROLocked()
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
	if s.styledStdout {
		rendered := tui.RenderMarkdown(text, tui.DefaultTheme(), s.width)
		fmt.Fprint(s.stdout, rendered)
		if !strings.HasSuffix(rendered, "\n") {
			fmt.Fprint(s.stdout, "\n")
		}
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
	return formatHeadlessDuration(ms)
}

func formatHeadlessDuration(ms int64) string {
	if ms >= 60_000 {
		totalSec := ms / 1000
		return fmt.Sprintf("%dm%ds", totalSec/60, totalSec%60)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}

func formatHeadlessTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	default:
		return fmt.Sprintf("%d", n)
	}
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

// headlessStreamJSONSink writes every runtime.Event immediately as one NDJSON line
// (no delta coalescing) so callers can stream tokens, thoughts, tools, and errors live.
type headlessStreamJSONSink struct {
	mu            sync.Mutex
	w             io.Writer
	omitSession   bool
	runMeta       map[string]any
	runStarted    bool
	runEnded      bool
	errorEmitted  bool
	lastRunID     string
	lastSessionID string
}

func newHeadlessStreamJSONSink(w io.Writer, omitSession bool, runMeta map[string]any) *headlessStreamJSONSink {
	var copied map[string]any
	if len(runMeta) > 0 {
		copied = make(map[string]any, len(runMeta))
		maps.Copy(copied, runMeta)
	}
	return &headlessStreamJSONSink{
		w:           w,
		omitSession: omitSession,
		runMeta:     copied,
	}
}

func (s *headlessStreamJSONSink) SetCwd(cwd string) {
	if cwd == "" {
		return
	}
	s.mu.Lock()
	if s.runMeta == nil {
		s.runMeta = map[string]any{}
	}
	s.runMeta["cwd"] = cwd
	s.mu.Unlock()
}

func (s *headlessStreamJSONSink) Emit(ev runtime.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.omitSession {
		ev.SessionID = ""
	}
	if ev.RunID != "" {
		s.lastRunID = ev.RunID
	}
	if ev.SessionID != "" {
		s.lastSessionID = ev.SessionID
	}
	switch ev.Type {
	case runtime.EventRunStart:
		s.runStarted = true
		s.runEnded = false
		if len(s.runMeta) > 0 {
			merged := make(map[string]any, len(s.runMeta)+len(ev.Meta))
			maps.Copy(merged, s.runMeta)
			maps.Copy(merged, ev.Meta)
			ev.Meta = merged
		}
	case runtime.EventRunEnd:
		s.runEnded = true
	case runtime.EventError:
		s.errorEmitted = true
	}
	writeNDJSONEvent(s.w, ev)
}

// EmitWarning emits a non-fatal startup or environment warning as a structured status event.
func (s *headlessStreamJSONSink) EmitWarning(component, message string, extra map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta := map[string]any{
		"level": "warning",
	}
	if component != "" {
		meta["component"] = component
	}
	maps.Copy(meta, extra)
	writeNDJSONEvent(s.w, runtime.Event{
		Type:   runtime.EventStatus,
		Status: strings.TrimSpace(message),
		Meta:   meta,
	})
}

// CloseWithError ensures the JSON stream terminates cleanly with a structured error event
// (and closing run_end if a run was open) without emitting duplicates, marking ce.Reported = true.
func (s *headlessStreamJSONSink) CloseWithError(ce *CLIError, stopReason string, res *runtime.RunResult) {
	if ce == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	runID := s.lastRunID
	sessionID := s.lastSessionID
	if res != nil {
		if res.RunID != "" {
			runID = res.RunID
		}
		if res.SessionID != "" {
			sessionID = res.SessionID
		}
	}
	if s.omitSession {
		sessionID = ""
	}

	if !s.errorEmitted {
		detail := ce.Detail()
		meta := map[string]any{}
		if detail.ExitCode != 0 {
			meta["exitCode"] = detail.ExitCode
		}
		if detail.Hint != "" {
			meta["hint"] = detail.Hint
		}
		if len(meta) == 0 {
			meta = nil
		}
		writeNDJSONEvent(s.w, runtime.Event{
			Type:      runtime.EventError,
			RunID:     runID,
			SessionID: sessionID,
			Error:     detail.Message,
			ErrorKind: detail.Kind,
			Retryable: detail.Retryable,
			Meta:      meta,
		})
		s.errorEmitted = true
	}

	if s.runStarted && !s.runEnded {
		sr := stopReason
		if sr == "" {
			if res != nil && res.StopReason != "" {
				sr = res.StopReason
			} else if ce.Kind == ErrKindCancelled {
				sr = runtime.StopCancelled
			} else {
				sr = runtime.StopError
			}
		}
		ev := runtime.Event{
			Type:       runtime.EventRunEnd,
			RunID:      runID,
			SessionID:  sessionID,
			StopReason: sr,
		}
		if res != nil {
			ev.Step = res.Steps
			ev.DurationMs = res.Duration.Milliseconds()
			if res.TotalUsage.Total() > 0 {
				u := res.TotalUsage
				ev.Usage = &u
			}
		}
		writeNDJSONEvent(s.w, ev)
		s.runEnded = true
	}
	ce.Reported = true
}

// headlessJSONResult is the single JSON document emitted by --format json in headless mode.
type headlessJSONResult struct {
	OK         bool             `json:"ok"`
	RunID      string           `json:"runId,omitempty"`
	SessionID  string           `json:"sessionId,omitempty"`
	Model      string           `json:"model,omitempty"`
	Text       string           `json:"text,omitempty"`
	Structured json.RawMessage  `json:"structured,omitempty"`
	StopReason string           `json:"stopReason,omitempty"`
	Steps      int              `json:"steps,omitempty"`
	DurationMs int64            `json:"durationMs,omitempty"`
	Usage      *runtime.Usage   `json:"usage,omitempty"`
	Warnings   []string         `json:"warnings,omitempty"`
	Error      *JSONErrorDetail `json:"error,omitempty"`
}

func writeHeadlessJSONResult(
	w io.Writer,
	res *runtime.RunResult,
	typed *runtime.TypedResult[json.RawMessage],
	ce *CLIError,
	fallbackModel string,
	noSession bool,
	warnings []string,
) error {
	out := headlessJSONResult{
		OK:       ce == nil,
		Model:    fallbackModel,
		Warnings: warnings,
	}
	if res != nil {
		out.RunID = res.RunID
		if !noSession {
			out.SessionID = res.SessionID
		}
		if res.Message.Model != "" {
			out.Model = res.Message.Model
		}
		out.StopReason = res.StopReason
		out.Steps = res.Steps
		out.DurationMs = res.Duration.Milliseconds()
		if res.TotalUsage.Total() > 0 {
			u := res.TotalUsage
			out.Usage = &u
		}
	}
	if typed != nil && ce == nil {
		raw := strings.TrimSpace(typed.Raw)
		out.Text = raw
		if json.Valid([]byte(raw)) {
			out.Structured = json.RawMessage(raw)
		}
	} else if res != nil && (res.StopReason == "" || res.StopReason == runtime.StopEndTurn || res.StopReason == runtime.StopMaxTokens) {
		out.Text = res.Message.Text()
	}
	if ce != nil {
		out.OK = false
		out.Error = ce.Detail()
		if out.StopReason == "" {
			if ce.Kind == ErrKindCancelled {
				out.StopReason = runtime.StopCancelled
			} else {
				out.StopReason = runtime.StopError
			}
		}
	}
	if err := writeJSONDoc(w, out); err != nil {
		return err
	}
	if ce != nil {
		return reportedError(ce.ExitCode, ce)
	}
	return nil
}

func truncateInline(s string, maxCells int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxCells <= 4 || ansi.StringWidth(s) <= maxCells {
		return s
	}
	return ansi.Truncate(s, maxCells, "…")
}
