package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool/builtin"
)

type activeTool struct {
	Name     string
	Summary  string
	ReadOnly bool
}

// runView tracks in-flight agent run state, tool activity, streaming buffers,
// approval prompts, and interactive ask_user cards.
type runView struct {
	running     bool
	details     bool
	cancel      context.CancelFunc
	started     time.Time
	statusText  string
	activeTools map[string]activeTool
	activeOrder []string
	thoughtBuf  strings.Builder
	textBuf     strings.Builder
	ro          host.ReadOnlyGroup

	pending      *approvalReqMsg
	pendingQueue []approvalReqMsg
	rejecting    bool
	rejectBuf    string

	question      *questionReqMsg
	questionQueue []questionReqMsg
	qCursor       int
	qCustomMode   bool
	qCustomBuf    string
}

func newRunView() runView {
	return runView{activeTools: map[string]activeTool{}}
}

func (r *runView) SetDetails(on bool) {
	r.details = on
}

// NeedsSpinner reports whether an animated spinner is currently visible on screen.
// Avoids ticking 12 FPS when idle, waiting on an interactive card, or streaming text.
func (r *runView) NeedsSpinner() bool {
	return r.running && r.pending == nil && r.question == nil && r.textBuf.Len() == 0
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
	r.ro.Reset()
	r.drainPendingOnStop()
	r.pending = nil
	r.pendingQueue = nil
	r.rejecting = false
	r.rejectBuf = ""
	r.question = nil
	r.questionQueue = nil
	r.qCursor = 0
	r.qCustomMode = false
	r.qCustomBuf = ""
}

func (r *runView) drainPendingOnStop() {
	if r.pending != nil {
		select {
		case r.pending.ReplyCh <- approvalDecision{Allowed: false}:
		default:
		}
		r.pending = nil
	}
	for _, req := range r.pendingQueue {
		select {
		case req.ReplyCh <- approvalDecision{Allowed: false}:
		default:
		}
	}
	r.pendingQueue = nil
	if r.question != nil {
		select {
		case r.question.ReplyCh <- builtin.QuestionAnswer{Cancelled: true}:
		default:
		}
		r.question = nil
	}
	for _, q := range r.questionQueue {
		select {
		case q.ReplyCh <- builtin.QuestionAnswer{Cancelled: true}:
		default:
		}
	}
	r.questionQueue = nil
}

func (r *runView) EnqueueApproval(req approvalReqMsg) {
	if r.pending == nil {
		cp := req
		r.pending = &cp
		return
	}
	r.pendingQueue = append(r.pendingQueue, req)
}

func (r *runView) Cancel() {
	if r.cancel != nil {
		r.cancel()
	}
	r.statusText = "Cancelling…"
}

func (r *runView) StartQuestion(req questionReqMsg) {
	if r.question != nil {
		r.questionQueue = append(r.questionQueue, req)
		return
	}
	q := req
	r.question = &q
	r.qCursor = 0
	r.qCustomBuf = ""
	r.qCustomMode = len(q.Req.Options) == 0
}

func (r *runView) finishQuestion() {
	r.qCursor = 0
	r.qCustomMode = false
	r.qCustomBuf = ""
	if len(r.questionQueue) > 0 {
		next := r.questionQueue[0]
		r.questionQueue = r.questionQueue[1:]
		r.question = &next
		r.qCustomMode = len(next.Req.Options) == 0
		return
	}
	r.question = nil
}

// FlushPendingReadOnly returns a formatted summary line for any buffered read-only
// tool calls and resets the buffer.
func (r *runView) FlushPendingReadOnly(th Theme, width int) string {
	single, header, totalMs, ok := r.ro.Flush(max(width-46, 20), truncateDisplay)
	if !ok {
		return ""
	}
	if single != "" {
		return single
	}
	if r.details {
		return th.Success.Render("  ✓ ") + header +
			th.Muted.Render(fmt.Sprintf("  (%dms)", totalMs))
	}
	calmHeader := strings.Replace(header, "explored ", "Reviewed ", 1)
	return th.Success.Render("  ✓ ") + th.Muted.Render(calmHeader)
}

// ApplyEvent updates live state and optionally returns completed transcript entries.
func (r *runView) ApplyEvent(ev runtime.Event, cwd string, th Theme, width int) []transcriptEntry {
	switch ev.Type {
	case runtime.EventStepStart:
		r.statusText = "Thinking…"
	case runtime.EventThoughtDelta:
		r.thoughtBuf.WriteString(ev.Delta)
		r.statusText = "Thinking…"
	case runtime.EventTextDelta:
		var flushed []transcriptEntry
		if ev.Delta != "" {
			if line := r.FlushPendingReadOnly(th, width); line != "" {
				flushed = append(flushed, plainEntry(line))
			}
		}
		r.textBuf.WriteString(ev.Delta)
		r.statusText = ""
		return flushed
	case runtime.EventToolStart:
		var entries []transcriptEntry
		// Flush intermediate narration chronologically before tools begin executing.
		if r.textBuf.Len() > 0 {
			if roLine := r.FlushPendingReadOnly(th, width); roLine != "" {
				entries = append(entries, plainEntry(roLine))
			}
			entries = append(entries, markdownEntry(r.textBuf.String()))
			r.textBuf.Reset()
		}
		if ev.ToolCall != nil {
			isRO := ev.ToolCall.ReadOnly
			if !isRO {
				if roLine := r.FlushPendingReadOnly(th, width); roLine != "" {
					entries = append(entries, plainEntry(roLine))
				}
			}
			summary := FormatToolSummary(ev.ToolCall.Name, ev.ToolCall.Input, cwd)
			r.activeTools[ev.ToolCall.ID] = activeTool{
				Name:     ev.ToolCall.Name,
				Summary:  summary,
				ReadOnly: isRO,
			}
			r.activeOrder = append(r.activeOrder, ev.ToolCall.ID)
			r.statusText = ""
		}
		return entries
	case runtime.EventToolEnd:
		if ev.ToolResult == nil {
			return nil
		}
		at, ok := r.activeTools[ev.ToolResult.ToolCallID]
		delete(r.activeTools, ev.ToolResult.ToolCallID)
		r.removeOrder(ev.ToolResult.ToolCallID)
		name, summary, isRO := ev.ToolResult.Name, "", false
		if ok {
			name, summary, isRO = at.Name, at.Summary, at.ReadOnly
		}
		display := name
		if summary != "" {
			display = fmt.Sprintf("%-5s %s", name, truncateDisplay(summary, max(width-28, 24)))
		}
		_, calmDone := humanToolActivity(name, truncateDisplay(summary, max(width-24, 24)))

		// ask_user already prints a clean Q&A (or cancelled) summary in HandleQuestionKey.
		if name == "ask_user" && (!ev.ToolResult.IsError || strings.Contains(ev.ToolResult.Content, "User cancelled")) {
			return nil
		}

		if ev.ToolResult.IsError {
			var entries []transcriptEntry
			if roLine := r.FlushPendingReadOnly(th, width); roLine != "" {
				entries = append(entries, plainEntry(roLine))
			}
			errPreview := truncateDisplay(ev.ToolResult.Content, max(width-10, 32))
			errLabel := display
			timing := ""
			if r.details {
				timing = th.Muted.Render(fmt.Sprintf("  (%dms)", ev.DurationMs))
			} else {
				errLabel = calmDone
			}
			entries = append(entries, plainEntry(th.Danger.Render("  ✗ ")+
				th.Bold.Render(errLabel)+
				timing+"\n"+
				th.Danger.Render("    "+errPreview)))
			return entries
		}

		var line string
		if r.details {
			line = th.Success.Render("  ✓ ") + display + th.Muted.Render(fmt.Sprintf("  (%dms)", ev.DurationMs))
		} else {
			line = th.Success.Render("  ✓ ") + th.Muted.Render(calmDone)
		}
		if isRO {
			lbl := name
			if summary != "" {
				if name == "bash" {
					if r.details {
						lbl = CompactBashLabel(summary)
					} else {
						_, lbl = humanBashActivity(summary)
					}
				} else if r.details {
					lbl = name + " " + truncateDisplay(summary, 24)
				} else {
					lbl = truncateDisplay(summary, 24)
				}
			}
			r.ro.Add(line, lbl, ev.DurationMs)
			return nil
		}

		var entries []transcriptEntry
		if roLine := r.FlushPendingReadOnly(th, width); roLine != "" {
			entries = append(entries, plainEntry(roLine))
		}
		entries = append(entries, plainEntry(line))
		return entries
	case runtime.EventSubAgent:
		if ev.SubAgent == nil {
			return nil
		}
		sub := ev.SubAgent
		switch sub.Event.Type {
		case runtime.EventToolStart:
			if sub.Event.ToolCall != nil {
				detail := sub.Event.ToolCall.Name
				if sum := FormatToolSummary(sub.Event.ToolCall.Name, sub.Event.ToolCall.Input, ""); sum != "" {
					detail += " " + truncateDisplay(sum, 32)
				}
				if at, ok := r.activeTools[sub.ToolCallID]; ok {
					at.Summary = detail
					r.activeTools[sub.ToolCallID] = at
				} else {
					r.statusText = fmt.Sprintf("%s · %s", sub.Name, detail)
				}
			}
		case runtime.EventStepStart:
			if sub.ToolCallID != "" {
				if at, ok := r.activeTools[sub.ToolCallID]; ok && at.Summary == "" {
					at.Summary = fmt.Sprintf("step %d…", sub.Event.Step)
					r.activeTools[sub.ToolCallID] = at
				}
			}
		}
	case runtime.EventCompactStart:
		r.statusText = "Compacting context…"
		return []transcriptEntry{plainEntry(th.Warning.Render("  ✦ compacting context: " + ev.Status))}
	case runtime.EventStatus:
		if st := strings.TrimSpace(ev.Status); st != "" {
			r.statusText = st
		}
	}
	return nil
}

// Finish finalizes the run and returns transcript entries for the completed turn.
func (r *runView) Finish(res *runtime.RunResult, err error, th Theme, width int) []transcriptEntry {
	r.running = false
	r.cancel = nil
	r.statusText = ""
	r.activeTools = map[string]activeTool{}
	r.activeOrder = nil
	r.drainPendingOnStop()
	r.rejecting = false
	r.rejectBuf = ""

	var entries []transcriptEntry
	if roLine := r.FlushPendingReadOnly(th, width); roLine != "" {
		entries = append(entries, plainEntry(roLine))
	}
	if r.details && r.thoughtBuf.Len() > 0 {
		elapsed := time.Since(r.started).Seconds()
		entries = append(entries, plainEntry(th.Muted.Render(fmt.Sprintf("▸ Thinking (%.1fs · %d chars)", elapsed, r.thoughtBuf.Len()))))
	}
	if r.textBuf.Len() > 0 {
		entries = append(entries, markdownEntry(r.textBuf.String()))
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			entries = append(entries, plainEntry(th.Muted.Render("· stopped")))
		} else {
			entries = append(entries, plainEntry(th.Danger.Render("✗ "+err.Error())))
		}
	} else if res != nil {
		if res.StopReason == "max_tokens" {
			entries = append(entries, plainEntry(th.Warning.Render("⚠ output truncated (hit max_tokens limit)")))
		}
		if r.details {
			if res.TotalUsage.Total() > 0 {
				entries = append(entries, plainEntry(th.Muted.Render(formatRunUsage(res))))
			}
		} else if res.Duration >= 500*time.Millisecond {
			entries = append(entries, plainEntry(th.Muted.Render(fmt.Sprintf("· %.1fs", res.Duration.Seconds()))))
		}
	}
	r.thoughtBuf.Reset()
	r.textBuf.Reset()
	return entries
}

// HandleApprovalKey processes keys while an approval card is active and returns
// (handled, auditLine) where auditLine is printed into the scrollback transcript.
func (r *runView) HandleApprovalKey(msg tea.KeyPressMsg, cwd string, th Theme, width int) (bool, string) {
	if r.pending == nil {
		return false, ""
	}
	req := r.pending
	shortTarget := approvalAuditTarget(req, cwd, width)

	if r.rejecting {
		switch msg.String() {
		case "ctrl+c":
			sendApproval(req.ReplyCh, approvalDecision{Allowed: false})
			r.clearPending()
			r.Cancel()
			return true, th.Danger.Render("  ↳ denied (cancelled): " + shortTarget)
		case "esc":
			r.rejecting = false
			r.rejectBuf = ""
			return true, ""
		case "enter":
			reason := strings.TrimSpace(r.rejectBuf)
			sendApproval(req.ReplyCh, approvalDecision{Allowed: false, RejectReason: reason})
			r.clearPending()
			if reason != "" {
				return true, th.Danger.Render(fmt.Sprintf("  ↳ denied (%q): %s", truncateDisplay(reason, 48), shortTarget))
			}
			return true, th.Danger.Render("  ↳ denied: " + shortTarget)
		case "backspace":
			r.rejectBuf = popLastRune(r.rejectBuf)
			return true, ""
		default:
			if msg.Text != "" {
				r.rejectBuf += msg.Text
			}
			return true, ""
		}
	}

	switch strings.ToLower(msg.String()) {
	case "y":
		sendApproval(req.ReplyCh, approvalDecision{Allowed: true})
		r.clearPending()
		return true, th.Muted.Render("  ↳ approved once: " + shortTarget)
	case "a":
		if req.ScopeLabel != "" && !req.Dangerous {
			sendApproval(req.ReplyCh, approvalDecision{Allowed: true, AllowSession: true})
			r.clearPending()
			return true, th.Muted.Render(fmt.Sprintf("  ↳ approved (session: %s)", req.ScopeLabel))
		}
		return true, th.Muted.Render("  · session allow is disabled for high-risk or unscoped commands (use [y] once)")
	case "p":
		if req.CanPersist && req.ScopeLabel != "" && !req.Dangerous {
			sendApproval(req.ReplyCh, approvalDecision{Allowed: true, AllowAlways: true})
			r.clearPending()
			return true, th.Success.Render(fmt.Sprintf("  ↳ approved (always: %s)", req.ScopeLabel))
		}
		return true, th.Muted.Render("  · always allow is not available for this command (use [y] once)")
	case "r":
		r.rejecting = true
		r.rejectBuf = ""
		return true, ""
	case "n", "esc":
		sendApproval(req.ReplyCh, approvalDecision{Allowed: false})
		r.clearPending()
		return true, th.Danger.Render("  ↳ denied: " + shortTarget)
	case "ctrl+c":
		sendApproval(req.ReplyCh, approvalDecision{Allowed: false})
		r.clearPending()
		r.Cancel()
		return true, th.Danger.Render("  ↳ denied (cancelled): " + shortTarget)
	}
	return true, ""
}

func sendApproval(ch chan approvalDecision, dec approvalDecision) {
	if ch == nil {
		return
	}
	select {
	case ch <- dec:
	default:
	}
}

func sendQuestion(ch chan builtin.QuestionAnswer, ans builtin.QuestionAnswer) {
	if ch == nil {
		return
	}
	select {
	case ch <- ans:
	default:
	}
}

func (r *runView) clearPending() {
	r.rejecting = false
	r.rejectBuf = ""
	if len(r.pendingQueue) > 0 {
		next := r.pendingQueue[0]
		r.pendingQueue = r.pendingQueue[1:]
		r.pending = &next
		return
	}
	r.pending = nil
}

// HandleQuestionKey processes keys while an ask_user card is active and returns
// (handled, auditLine) where auditLine is printed into the scrollback transcript.
func (r *runView) HandleQuestionKey(msg tea.KeyPressMsg, th Theme, width int) (bool, string) {
	if r.question == nil {
		return false, ""
	}
	q := r.question
	shortQ := truncateDisplay(q.Req.Question, max(width/2, 24))

	if r.qCustomMode {
		switch msg.String() {
		case "ctrl+c":
			sendQuestion(q.ReplyCh, builtin.QuestionAnswer{Cancelled: true})
			r.finishQuestion()
			r.Cancel()
			return true, th.Muted.Render("  ? " + shortQ + " → (cancelled)")
		case "esc":
			if len(q.Req.Options) > 0 {
				r.qCustomMode = false
				r.qCustomBuf = ""
				return true, ""
			}
			sendQuestion(q.ReplyCh, builtin.QuestionAnswer{Cancelled: true})
			r.finishQuestion()
			return true, th.Muted.Render("  ? " + shortQ + " → (cancelled)")
		case "enter":
			ans := strings.TrimSpace(r.qCustomBuf)
			if ans == "" {
				return true, ""
			}
			sendQuestion(q.ReplyCh, builtin.QuestionAnswer{Freeform: ans})
			r.finishQuestion()
			return true, th.Accent.Render("  ? ") + shortQ + th.Muted.Render(" → ") + th.Bold.Render(truncateDisplay(ans, max(width/2, 24)))
		case "backspace":
			r.qCustomBuf = popLastRune(r.qCustomBuf)
			return true, ""
		default:
			if msg.Text != "" {
				r.qCustomBuf += msg.Text
			}
			return true, ""
		}
	}

	totalRows := len(q.Req.Options)
	hasCustomRow := q.Req.AllowFreeform
	if hasCustomRow {
		totalRows++
	}

	switch msg.String() {
	case "ctrl+c":
		sendQuestion(q.ReplyCh, builtin.QuestionAnswer{Cancelled: true})
		r.finishQuestion()
		r.Cancel()
		return true, th.Muted.Render("  ? " + shortQ + " → (cancelled)")
	case "esc":
		sendQuestion(q.ReplyCh, builtin.QuestionAnswer{Cancelled: true})
		r.finishQuestion()
		return true, th.Muted.Render("  ? " + shortQ + " → (cancelled)")
	case "up", "k":
		if totalRows > 0 {
			r.qCursor = (r.qCursor - 1 + totalRows) % totalRows
		}
		return true, ""
	case "down", "j":
		if totalRows > 0 {
			r.qCursor = (r.qCursor + 1) % totalRows
		}
		return true, ""
	case "enter":
		if hasCustomRow && r.qCursor == len(q.Req.Options) {
			r.qCustomMode = true
			r.qCustomBuf = ""
			return true, ""
		}
		if r.qCursor >= 0 && r.qCursor < len(q.Req.Options) {
			chosen := q.Req.Options[r.qCursor].Label
			sendQuestion(q.ReplyCh, builtin.QuestionAnswer{Selected: chosen})
			r.finishQuestion()
			return true, th.Accent.Render("  ? ") + shortQ + th.Muted.Render(" → ") + th.Bold.Render(chosen)
		}
		return true, ""
	default:
		if len(msg.Text) == 1 && msg.Text[0] >= '1' && msg.Text[0] <= '9' {
			idx := int(msg.Text[0] - '1')
			if idx < len(q.Req.Options) {
				chosen := q.Req.Options[idx].Label
				sendQuestion(q.ReplyCh, builtin.QuestionAnswer{Selected: chosen})
				r.finishQuestion()
				return true, th.Accent.Render("  ? ") + shortQ + th.Muted.Render(" → ") + th.Bold.Render(chosen)
			}
			if hasCustomRow && idx == len(q.Req.Options) {
				r.qCustomMode = true
				r.qCustomBuf = ""
				return true, ""
			}
		}
	}
	return true, ""
}

func (r *runView) View(spin spinner.Model, cwd string, th Theme, width, height int) (string, *tea.Cursor) {
	if r.pending != nil {
		return r.renderApprovalCard(cwd, th, width)
	}
	if r.question != nil {
		return r.renderQuestionCard(th, width)
	}
	if !r.running {
		return "", nil
	}
	maxW := contentWidth(width)
	if maxW < 1 {
		maxW = 1
	}
	if r.textBuf.Len() > 0 {
		// Markdown is already fitted to contentWidth. Do not wrap it again.
		lines := strings.Split(RenderMarkdown(r.textBuf.String(), th, width), "\n")
		if height > 0 {
			maxLines := max(height-8, 6)
			if len(lines) > maxLines {
				hidden := len(lines) - (maxLines - 1)
				tail := lines[len(lines)-(maxLines-1):]
				header := th.Muted.Render(ansi.Truncate(fmt.Sprintf("… (streaming · %d lines above)", hidden), maxW, "…"))
				return header + "\n" + strings.Join(tail, "\n"), nil
			}
		}
		return strings.Join(lines, "\n"), nil
	}
	if len(r.activeOrder) > 0 {
		if !r.details {
			// Lock calm-mode tool activity to a single stable line so parallel tools never
			// bounce the composer and status bar up and down.
			first, ok := r.activeTools[r.activeOrder[0]]
			if !ok {
				return ansi.Truncate(fmt.Sprintf("  %s %s", th.Accent.Render(spin.View()), th.Muted.Render("Working…")), maxW, "…"), nil
			}
			activeLbl, _ := humanToolActivity(first.Name, truncateDisplay(first.Summary, max(maxW-20, 1)))
			var meta []string
			if extra := len(r.activeOrder) - 1; extra > 0 {
				meta = append(meta, fmt.Sprintf("+%d active", extra))
			}
			if c := r.ro.Count(); c > 0 {
				meta = append(meta, fmt.Sprintf("%d reviewed", c))
			}
			suffix := ""
			if len(meta) > 0 {
				suffix = " (" + strings.Join(meta, " · ") + ")"
			}
			line := fmt.Sprintf("  %s %s", th.Accent.Render(spin.View()), th.Muted.Render(activeLbl+"…"+suffix))
			return ansi.Truncate(line, maxW, "…"), nil
		}

		// Details mode: show up to 4 active tools cleanly, each clamped to a single row.
		var rows []string
		maxSum := max(maxW-16, 1)
		limit := min(len(r.activeOrder), 4)
		for _, id := range r.activeOrder[:limit] {
			at, ok := r.activeTools[id]
			if !ok {
				continue
			}
			line := fmt.Sprintf("  %s %s", th.Accent.Render(spin.View()), th.Bold.Render(at.Name))
			if at.Summary != "" {
				line += "  " + th.Muted.Render(truncateDisplay(at.Summary, maxSum))
			}
			rows = append(rows, ansi.Truncate(line, maxW, "…"))
		}
		if extra := len(r.activeOrder) - limit; extra > 0 {
			rows = append(rows, ansi.Truncate(th.Muted.Render(fmt.Sprintf("    (+%d more active)", extra)), maxW, "…"))
		}
		if c := r.ro.Count(); c > 0 {
			unit := "ops"
			if c == 1 {
				unit = "op"
			}
			rows = append(rows, ansi.Truncate(th.Muted.Render(fmt.Sprintf("    (%d read-only %s completed)", c, unit)), maxW, "…"))
		}
		return strings.Join(rows, "\n"), nil
	}
	if c := r.ro.Count(); c > 0 {
		var detail string
		if r.details {
			unit := "ops"
			if c == 1 {
				unit = "op"
			}
			detail = fmt.Sprintf("Exploring… (%d read-only %s)", c, unit)
			if st := strings.TrimSpace(r.statusText); st != "" {
				detail = fmt.Sprintf("Exploring… (%d read-only %s · %s)", c, unit, st)
			}
		} else {
			unit := "items"
			if c == 1 {
				unit = "item"
			}
			detail = fmt.Sprintf("Reviewing workspace… (%d %s)", c, unit)
		}
		line := fmt.Sprintf("  %s %s", th.Accent.Render(spin.View()), th.Muted.Render(detail))
		return ansi.Truncate(line, maxW, "…"), nil
	}
	line := ansi.Truncate(fmt.Sprintf("  %s %s", th.Accent.Render(spin.View()), th.Muted.Render(r.statusText)), maxW, "…")
	if r.details && r.thoughtBuf.Len() > 0 {
		if preview := lastLinePreview(r.thoughtBuf.String(), max(maxW-6, 1)); preview != "" {
			line += "\n" + ansi.Truncate("    "+th.Thought.Render(preview), maxW, "…")
		}
	}
	return line, nil
}

func (r *runView) renderApprovalCard(cwd string, th Theme, width int) (string, *tea.Cursor) {
	req := r.pending
	summary := FormatToolSummary(req.Call.Name, req.Call.Input, cwd)
	boxW := cappedBoxWidth(width, 96)
	innerW := max(boxW-6, 1)

	headline := humanApprovalHeadline(req.Call.Name, summary)
	var body strings.Builder
	if req.Dangerous {
		body.WriteString(th.DangerBadge.Render("DANGEROUS") + " " + th.Danger.Render(headline) + "\n")
	} else {
		body.WriteString(th.Warning.Render(headline) + "\n")
	}

	if summary != "" {
		prefix := "  "
		if req.Call.Name == "bash" {
			prefix = "  $ "
		}
		lines := wrapLines(summary, max(innerW-ansi.StringWidth(prefix), 1), 8)
		for i, ln := range lines {
			if i == 0 {
				body.WriteString(th.Bold.Render(prefix+ln) + "\n")
			} else {
				body.WriteString(th.Bold.Render("    "+ln) + "\n")
			}
		}
	}

	if len(req.SubItems) > 0 {
		body.WriteString(th.Muted.Render(fmt.Sprintf("  Operations requiring approval (%d):", len(req.SubItems))) + "\n")
		limit := min(len(req.SubItems), 6)
		for i := 0; i < limit; i++ {
			body.WriteString(th.Muted.Render("    • "+truncateDisplay(req.SubItems[i], max(innerW-6, 1))) + "\n")
		}
		if len(req.SubItems) > limit {
			body.WriteString(th.Muted.Render(fmt.Sprintf("    … (+%d more)", len(req.SubItems)-limit)) + "\n")
		}
	}

	if req.Reason != "" {
		reasonStyle := th.Muted
		if req.Dangerous {
			reasonStyle = th.Danger
		}
		body.WriteString(reasonStyle.Render("  "+truncateDisplay(req.Reason, max(innerW-2, 1))) + "\n")
	}

	var cur *tea.Cursor
	if r.rejecting {
		body.WriteString("\n")
		cursorY := strings.Count(body.String(), "\n") + 1
		cursorX := 2 + ansi.StringWidth("  Reject reason: ") + ansi.StringWidth(r.rejectBuf)
		cur = tea.NewCursor(cursorX, cursorY)
		cur.Shape = tea.CursorBar
		cur.Blink = true
		body.WriteString(th.Danger.Render("  Reject reason: ") + th.Bold.Render(r.rejectBuf) + "\n")
		body.WriteString(th.Muted.Render("  Enter send feedback · Esc back"))
	} else {
		var actions []string
		actions = append(actions, th.Accent.Render("[y]")+" once")
		if req.ScopeLabel != "" && !req.Dangerous {
			scopeDisplay := req.ScopeLabel
			if req.Call.Name == "bash" {
				scopeDisplay = fmt.Sprintf("%q", scopeDisplay)
			}
			actions = append(actions, fmt.Sprintf("%s allow %s (session)", th.Accent.Render("[a]"), scopeDisplay))
			if req.CanPersist {
				actions = append(actions, fmt.Sprintf("%s always %s", th.Accent.Render("[p]"), scopeDisplay))
			}
		}
		actions = append(actions, th.Accent.Render("[r]")+" reject+reason")
		actions = append(actions, th.Muted.Render("[n/Esc]")+" deny")
		body.WriteString("\n" + th.Muted.Render(ansi.Truncate(strings.Join(actions, "   "), innerW, "…")))
	}

	if req.Dangerous {
		return th.DangerBox.Width(boxW).Render(body.String()), cur
	}
	return th.ApprovalBox.Width(boxW).Render(body.String()), cur
}

func (r *runView) renderQuestionCard(th Theme, width int) (string, *tea.Cursor) {
	q := r.question
	boxW := cappedBoxWidth(width, 96)
	innerW := max(boxW-6, 1)

	var body strings.Builder
	body.WriteString(th.Heading.Render("? Question") + "\n")
	for _, ln := range wrapLines(q.Req.Question, max(innerW-2, 1), 6) {
		body.WriteString("  " + th.Bold.Render(ln) + "\n")
	}

	if r.qCustomMode {
		body.WriteString("\n")
		cursorY := strings.Count(body.String(), "\n") + 1
		cursorX := 2 + ansi.StringWidth("  Answer: ") + ansi.StringWidth(r.qCustomBuf)
		cur := tea.NewCursor(cursorX, cursorY)
		cur.Shape = tea.CursorBar
		cur.Blink = true
		body.WriteString("  " + th.Accent.Render("Answer: ") + th.Bold.Render(r.qCustomBuf) + "\n")
		hint := "  Enter submit · Esc cancel"
		if len(q.Req.Options) > 0 {
			hint = "  Enter submit · Esc back to options"
		}
		body.WriteString(th.Muted.Render(ansi.Truncate(hint, innerW, "…")))
		return th.QuestionBox.Width(boxW).Render(body.String()), cur
	}

	body.WriteByte('\n')
	for i, opt := range q.Req.Options {
		prefix := "  "
		label := fmt.Sprintf("%d. %s", i+1, opt.Label)
		if i == r.qCursor {
			prefix = th.Accent.Render("▸ ")
			label = th.PickerActive.Render(label)
		}
		line := prefix + label
		if opt.Description != "" {
			line += " " + th.Muted.Render("— "+truncateDisplay(opt.Description, max(innerW-ansi.StringWidth(opt.Label)-10, 1)))
		}
		body.WriteString(ansi.Truncate(line, innerW, "…") + "\n")
	}
	if q.Req.AllowFreeform {
		idx := len(q.Req.Options)
		prefix := "  "
		label := fmt.Sprintf("%d. Type custom answer…", idx+1)
		if r.qCursor == idx {
			prefix = th.Accent.Render("▸ ")
			label = th.PickerActive.Render(label)
		}
		body.WriteString(prefix + label + "\n")
	}
	body.WriteString("\n" + th.Muted.Render(ansi.Truncate("  ↑/↓ move · 1-9 quick select · Enter confirm · Esc cancel", innerW, "…")))
	return th.QuestionBox.Width(boxW).Render(body.String()), nil
}

func approvalAuditTarget(req *approvalReqMsg, cwd string, width int) string {
	summary := FormatToolSummary(req.Call.Name, req.Call.Input, cwd)
	if summary == "" {
		return req.Call.Name
	}
	return truncateDisplay(summary, max(width-30, 28))
}

func popLastRune(s string) string {
	if s == "" {
		return ""
	}
	_, size := utf8.DecodeLastRuneInString(s)
	return s[:len(s)-size]
}

func (r *runView) removeOrder(id string) {
	for i, cur := range r.activeOrder {
		if cur == id {
			r.activeOrder = append(r.activeOrder[:i], r.activeOrder[i+1:]...)
			return
		}
	}
}
