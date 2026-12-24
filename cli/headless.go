package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/skoowoo/axle/agent"
	"github.com/skoowoo/axle/permission"
)

func defaultPermissionMode(isOneShot bool, permMode string) permission.Mode {
	if permMode != "" {
		return permission.Mode(permMode)
	}
	if isOneShot {
		return permission.ModeReadOnly
	}
	return permission.ModeSafe
}

func headlessSafeApprover() agent.Approver {
	return agent.ApproverFunc(func(_ context.Context, call agent.ToolCall, _ string) (bool, error) {
		return false, fmt.Errorf("approval required for %s; re-run with --permission-mode bypass", call.Name)
	})
}

func headlessRunError(res *agent.RunResult) error {
	if res == nil {
		return nil
	}
	switch res.StopReason {
	case "error", "cancelled", "max_steps":
		return fmt.Errorf("run stopped: %s", res.StopReason)
	default:
		return nil
	}
}

func newHeadlessTextSink(verbose bool) agent.EventSink {
	return newHeadlessTextSinkTo(os.Stdout, os.Stderr, verbose)
}

func newHeadlessTextSinkTo(stdout, stderr io.Writer, verbose bool) agent.EventSink {
	var mu sync.Mutex
	inThought := false
	hasText := false
	needBreak := false
	lastChar := byte(0)
	ensureStdoutNL := func() {
		if hasText && lastChar != '\n' {
			fmt.Fprint(stdout, "\n")
			lastChar = '\n'
		}
	}
	endThought := func() {
		if inThought {
			inThought = false
			fmt.Fprintln(stderr)
		}
	}
	return agent.EventSinkFunc(func(ev agent.Event) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Type {
		case agent.EventThoughtDelta:
			if !verbose {
				return
			}
			if !inThought {
				inThought = true
				fmt.Fprint(stderr, "[thinking] ")
			}
			fmt.Fprint(stderr, ev.Delta)
		case agent.EventTextDelta:
			if verbose {
				endThought()
			}
			if needBreak && ev.Delta != "" {
				needBreak = false
				if lastChar == '\n' {
					fmt.Fprint(stdout, "\n")
				} else {
					fmt.Fprint(stdout, "\n\n")
				}
			}
			fmt.Fprint(stdout, ev.Delta)
			if len(ev.Delta) > 0 {
				hasText = true
				lastChar = ev.Delta[len(ev.Delta)-1]
			}
		case agent.EventToolStart:
			if hasText {
				needBreak = true
			}
			if !verbose {
				return
			}
			endThought()
			if ev.ToolCall != nil {
				fmt.Fprintf(stderr, "[tool] %s %s\n", ev.ToolCall.Name, truncateInline(string(ev.ToolCall.Input), 140))
			}
		case agent.EventToolEnd:
			if !verbose || ev.ToolResult == nil {
				return
			}
			if ev.ToolResult.IsError {
				fmt.Fprintf(stderr, "  ✗ %s (%dms): %s\n", ev.ToolResult.Name, ev.DurationMs, truncateInline(ev.ToolResult.Content, 180))
			} else {
				fmt.Fprintf(stderr, "  ✓ %s (%dms, %d bytes)\n", ev.ToolResult.Name, ev.DurationMs, len(ev.ToolResult.Content))
			}
		case agent.EventCompactStart:
			if verbose {
				endThought()
				fmt.Fprintf(stderr, "[compact] %s\n", ev.Status)
			}
		case agent.EventError:
			if verbose {
				endThought()
				fmt.Fprintf(stderr, "[error] %s\n", ev.Error)
			}
		case agent.EventRunEnd:
			if verbose {
				endThought()
			}
			ensureStdoutNL()
			if verbose && ev.Usage != nil && ev.Usage.Total() > 0 {
				fmt.Fprintf(stderr, "· in %d", ev.Usage.InputTokens)
				if ev.Usage.CacheReadTokens > 0 {
					fmt.Fprintf(stderr, " (cache %d)", ev.Usage.CacheReadTokens)
				}
				fmt.Fprintf(stderr, " · out %d · %d step(s) · %.1fs\n",
					ev.Usage.OutputTokens, ev.Step, float64(ev.DurationMs)/1000)
			}
		}
	})
}

type headlessJSONSink struct {
	mu          sync.Mutex
	w           io.Writer
	omitSession bool
	pending     *agent.Event
	buf         strings.Builder
}

func newHeadlessJSONSink(w io.Writer, omitSession bool) *headlessJSONSink {
	return &headlessJSONSink{w: w, omitSession: omitSession}
}

func (s *headlessJSONSink) Emit(ev agent.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.omitSession {
		ev.SessionID = ""
	}
	if ev.Type == agent.EventTextDelta || ev.Type == agent.EventThoughtDelta {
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

func (s *headlessJSONSink) writeLocked(ev agent.Event) {
	b, _ := json.Marshal(ev)
	_, _ = s.w.Write(append(b, '\n'))
}

func truncateInline(s string, max int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
