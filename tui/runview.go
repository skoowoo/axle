package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	"github.com/skoowoo/axle/runtime"
)

type activeTool struct {
	Name    string
	Summary string
}

// runView tracks in-flight agent run state, tool activity, streaming buffers, and approval prompts.
type runView struct {
	running       bool
	cancel        context.CancelFunc
	started       time.Time
	statusText    string
	activeTools   map[string]activeTool
	activeOrder   []string
	thoughtBuf    strings.Builder
	textBuf       strings.Builder
	needTextBreak bool
	lastThought   string
	showThought   bool
	lastTool      string
	showTool      bool
	pending       *approvalReqMsg
}

func newRunView() runView {
	return runView{activeTools: map[string]activeTool{}}
}

func (r *runView) Start(cancel context.CancelFunc) {
	r.running = true
	r.cancel = cancel
	r.started = time.Now()
	r.statusText = "Thinking…"
	r.activeTools = map[string]activeTool{}
	r.activeOrder = nil
	r.thoughtBuf.Reset()
	r.textBuf.Reset()
	r.needTextBreak = false
	r.pending = nil
}

func (r *runView) Cancel() {
	if r.cancel != nil {
		r.cancel()
	}
	r.statusText = "Cancelling…"
}

// ApplyEvent updates live state and optionally returns a completed line to print above the view.
func (r *runView) ApplyEvent(ev runtime.Event, cwd string, th Theme, width int) string {
	switch ev.Type {
	case runtime.EventStepStart:
		r.statusText = "Thinking…"
	case runtime.EventThoughtDelta:
		r.thoughtBuf.WriteString(ev.Delta)
		r.statusText = "Thinking…"
	case runtime.EventTextDelta:
		if r.needTextBreak && ev.Delta != "" {
			r.needTextBreak = false
			cur := r.textBuf.String()
			if strings.HasSuffix(cur, "\n") && !strings.HasSuffix(cur, "\n\n") {
				r.textBuf.WriteByte('\n')
			} else if !strings.HasSuffix(cur, "\n\n") {
				r.textBuf.WriteString("\n\n")
			}
		}
		r.textBuf.WriteString(ev.Delta)
		r.statusText = ""
	case runtime.EventToolStart:
		if r.textBuf.Len() > 0 {
			r.needTextBreak = true
		}
		if ev.ToolCall != nil {
			summary := formatToolSummary(ev.ToolCall.Name, ev.ToolCall.Input, cwd)
			r.activeTools[ev.ToolCall.ID] = activeTool{Name: ev.ToolCall.Name, Summary: summary}
			r.activeOrder = append(r.activeOrder, ev.ToolCall.ID)
			r.statusText = ""
		}
	case runtime.EventToolEnd:
		if ev.ToolResult == nil {
			return ""
		}
		at, ok := r.activeTools[ev.ToolResult.ToolCallID]
		delete(r.activeTools, ev.ToolResult.ToolCallID)
		r.removeOrder(ev.ToolResult.ToolCallID)
		name, summary := ev.ToolResult.Name, ""
		if ok {
			name, summary = at.Name, at.Summary
		}
		display := name
		if summary != "" {
			display = fmt.Sprintf("%-5s %s", name, truncateDisplay(summary, max(width-28, 24)))
		}
		r.lastTool = ev.ToolResult.Content
		if ev.ToolResult.IsError {
			errPreview := truncateDisplay(ev.ToolResult.Content, max(width-10, 32))
			return th.Danger.Render("  ✗ ") +
				th.Bold.Render(display) +
				th.Muted.Render(fmt.Sprintf("  (%dms)", ev.DurationMs)) + "\n" +
				th.Danger.Render("    "+errPreview)
		}
		line := th.Success.Render("  ✓ ") + display + th.Muted.Render(fmt.Sprintf("  (%dms)", ev.DurationMs))
		if r.showTool && r.lastTool != "" {
			line += "\n" + th.Muted.Render(truncateDisplay(r.lastTool, max(width-6, 32)))
		}
		return line
	case runtime.EventCompactStart:
		r.statusText = "Compacting context…"
		return th.Warning.Render("  ✦ compacting context: " + ev.Status)
	}
	return ""
}

// Finish finalizes the run and returns the formatted transcript block to print above the view.
func (r *runView) Finish(res *runtime.RunResult, err error, th Theme, width int) string {
	r.running = false
	r.cancel = nil
	r.statusText = ""
	r.activeTools = map[string]activeTool{}
	r.activeOrder = nil
	r.pending = nil

	var blocks []string
	if r.thoughtBuf.Len() > 0 {
		r.lastThought = r.thoughtBuf.String()
		elapsed := time.Since(r.started).Seconds()
		summary := th.Muted.Render(fmt.Sprintf("▸ Thinking (%.1fs · %d chars)", elapsed, len(r.lastThought)))
		if r.showThought {
			summary += "\n" + th.Thought.Render(r.lastThought)
		}
		blocks = append(blocks, summary)
	}
	if r.textBuf.Len() > 0 {
		blocks = append(blocks, RenderMarkdown(r.textBuf.String(), th, width))
	}
	if err != nil {
		blocks = append(blocks, th.Danger.Render("✗ "+err.Error()))
	} else if res != nil && res.TotalUsage.Total() > 0 {
		blocks = append(blocks, th.Muted.Render(formatRunUsage(res)))
	}
	r.thoughtBuf.Reset()
	r.textBuf.Reset()
	if len(blocks) == 0 {
		return ""
	}
	return "\n" + strings.Join(blocks, "\n\n") + "\n"
}

func (r *runView) HandleApprovalKey(key string) bool {
	if r.pending == nil {
		return false
	}
	switch strings.ToLower(key) {
	case "y":
		r.pending.ReplyCh <- approvalDecision{Allowed: true}
		r.pending = nil
	case "a":
		if r.pending.ScopeLabel != "" {
			r.pending.ReplyCh <- approvalDecision{Allowed: true, AllowSession: true}
			r.pending = nil
		}
	case "n", "esc":
		r.pending.ReplyCh <- approvalDecision{Allowed: false}
		r.pending = nil
	case "ctrl+c":
		r.pending.ReplyCh <- approvalDecision{Allowed: false}
		r.pending = nil
		r.Cancel()
	}
	return true
}

func (r *runView) View(spin spinner.Model, cwd string, th Theme, width int) string {
	if r.pending != nil {
		return r.renderApprovalCard(cwd, th, width)
	}
	if !r.running {
		return ""
	}
	if r.textBuf.Len() > 0 {
		return RenderMarkdown(r.textBuf.String(), th, width)
	}
	if len(r.activeOrder) > 0 {
		var rows []string
		maxSum := max(width-16, 24)
		for _, id := range r.activeOrder {
			at, ok := r.activeTools[id]
			if !ok {
				continue
			}
			line := fmt.Sprintf("  %s %s", th.Accent.Render(spin.View()), th.Bold.Render(at.Name))
			if at.Summary != "" {
				line += "  " + th.Muted.Render(truncateDisplay(at.Summary, maxSum))
			}
			rows = append(rows, line)
		}
		return strings.Join(rows, "\n")
	}
	line := fmt.Sprintf("  %s %s", th.Accent.Render(spin.View()), th.Muted.Render(r.statusText))
	if r.thoughtBuf.Len() > 0 {
		if preview := lastLinePreview(r.thoughtBuf.String(), max(width-8, 24)); preview != "" {
			line += "\n    " + th.Thought.Render(preview)
		}
	}
	return line
}

func (r *runView) renderApprovalCard(cwd string, th Theme, width int) string {
	summary := formatToolSummary(r.pending.Call.Name, r.pending.Call.Input, cwd)
	boxW := min(max(width-2, 44), 92)
	innerW := max(boxW-6, 30)

	var body strings.Builder
	body.WriteString(th.Warning.Render("Allow "+r.pending.Call.Name+"?") + "\n")
	if summary != "" {
		prefix := "  "
		if r.pending.Call.Name == "bash" {
			prefix = "  $ "
		}
		body.WriteString(th.Bold.Render(prefix+truncateDisplay(summary, innerW-len(prefix))) + "\n")
	}
	if r.pending.Reason != "" && r.pending.Call.Name == "bash" {
		body.WriteString(th.Muted.Render("  "+truncateDisplay(r.pending.Reason, innerW-2)) + "\n")
	}
	if r.pending.ScopeLabel != "" {
		scopeDisplay := r.pending.ScopeLabel
		if r.pending.Call.Name == "bash" {
			scopeDisplay = fmt.Sprintf("%q", scopeDisplay)
		}
		body.WriteString("\n" + th.Muted.Render(fmt.Sprintf(
			"%s once   %s allow %s (session)   %s deny",
			th.Accent.Render("[y]"),
			th.Accent.Render("[a]"),
			scopeDisplay,
			th.Muted.Render("[n/Esc]"),
		)))
	} else {
		body.WriteString("\n" + th.Muted.Render(fmt.Sprintf(
			"%s once   %s deny",
			th.Accent.Render("[y]"),
			th.Muted.Render("[n/Esc]"),
		)))
	}
	return th.ApprovalBox.Width(boxW).Render(body.String())
}

func (r *runView) removeOrder(id string) {
	for i, cur := range r.activeOrder {
		if cur == id {
			r.activeOrder = append(r.activeOrder[:i], r.activeOrder[i+1:]...)
			return
		}
	}
}
